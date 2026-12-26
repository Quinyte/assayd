// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Issue #383. A published tool route is deleted and another object takes its
// name, so the UID in the publication record no longer matches. Design 30
// decides who owns a managed name by the Agent UID label: with this Agent's the
// object is assayd's to withdraw, and with anything else assayd never adopts,
// changes or deletes it, and says so.

// replaceToolRoute puts a new object, still forwarding, at the route's name.
func replaceToolRoute(t *testing.T, old *gatewayv1.HTTPRoute, agentUIDLabel string) *gatewayv1.HTTPRoute {
	t.Helper()
	ctx := context.Background()
	next := old.DeepCopy()
	if err := k8s.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	next.ObjectMeta = metav1.ObjectMeta{Namespace: old.Namespace, Name: old.Name, Labels: old.DeepCopy().Labels}
	next.Status = gatewayv1.HTTPRouteStatus{}
	if agentUIDLabel == "" {
		delete(next.Labels, controller.LabelAgentUID)
	} else {
		next.Labels[controller.LabelAgentUID] = agentUIDLabel
	}
	if err := k8s.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	if next.UID == old.UID || !toolRouteForwards(next) {
		t.Fatal("setup: the replacement is not another object that forwards")
	}
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8s.Delete(context.Background(), next)) })
	return next
}

func toolRouteForwards(route *gatewayv1.HTTPRoute) bool {
	if route == nil {
		return false
	}
	for _, rule := range route.Spec.Rules {
		if len(rule.BackendRefs) > 0 {
			return true
		}
	}
	return false
}

func TestAReplacedToolRouteOfThisAgentIsWithdrawnAndPublishedAgain(t *testing.T) {
	const name = "replaced-own"
	a, r, old := publishedToolsAgent(t, name)
	next := replaceToolRoute(t, old, string(a.UID))

	reconcileOnce(t, r, a)
	if toolRouteForwards(toolRouteExists(t, a.Namespace, name)) {
		t.Fatal("the replaced tool route still forwards")
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)

	for range 2 {
		acceptToolRoute(t, a.Namespace, name)
		reconcileOnce(t, r, a)
	}
	if live := toolRouteExists(t, a.Namespace, name); live.UID != next.UID || !toolRouteForwards(live) {
		t.Fatal("the withdrawn replacement was not published again")
	}
	if tp := liveAgent(t, a).Status.ToolPolicy; tp == nil || tp.RouteUID != next.UID {
		t.Fatalf("the record does not name the live route: %+v", tp)
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
}

// The next revision's material may never resolve, so the withdrawal cannot wait
// for the pass that publishes.
func TestAReplacedToolRouteIsWithdrawnBeforeAnUnresolvedMaterialReturn(t *testing.T) {
	const name = "replaced-unresolved"
	a, r, old := publishedToolsAgent(t, name)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "missing-for-a-replaced-route"},
		}}}
	})
	replaceToolRoute(t, old, string(a.UID))

	reconcileOnce(t, r, a)
	if toolRouteForwards(toolRouteExists(t, a.Namespace, name)) {
		t.Fatal("the replaced tool route still forwards")
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
}

func TestAReplacedToolRouteOfThisAgentIsRemovedWithItsBinding(t *testing.T) {
	const name = "replaced-unbound"
	a, r, old := publishedToolsAgent(t, name)
	replaceToolRoute(t, old, string(a.UID))
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = nil })

	reconcileOnce(t, r, a)
	if toolRouteForwards(toolRouteExists(t, a.Namespace, name)) {
		t.Fatal("removing the binding left the replaced tool route forwarding")
	}
	if toolPolicyExists(t, a.Namespace, name) == nil || liveAgent(t, a).Status.ToolPolicy == nil {
		t.Fatal("the policy or the record went before the Gateway reported the withdrawal")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if toolRouteExists(t, a.Namespace, name) != nil || toolPolicyExists(t, a.Namespace, name) != nil ||
		liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("a confirmed withdrawal left the replaced route, its policy or the record")
	}
}

func TestDeletingTheAgentRemovesItsReplacedToolRouteBeforeThePolicy(t *testing.T) {
	const name = "replaced-delete"
	ctx := context.Background()
	a, r, old := publishedToolsAgent(t, name)
	setHold(t, replaceToolRoute(t, old, string(a.UID)), true)
	if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	confirmWithdrawal(t, r, a)
	reconcileOnce(t, r, a)
	route := toolRouteExists(t, a.Namespace, name)
	if route == nil || route.DeletionTimestamp.IsZero() {
		t.Fatal("teardown did not delete the replaced tool route")
	}
	if toolPolicyExists(t, a.Namespace, name) == nil {
		t.Fatal("teardown deleted the policy while the route was still there")
	}
	setHold(t, route, false)
	reconcileOnce(t, r, a)
	if toolRouteExists(t, a.Namespace, name) != nil || toolPolicyExists(t, a.Namespace, name) != nil {
		t.Fatal("teardown left the replaced route or its policy")
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Agent is still there: %v", err)
	}
}

func TestSomeoneElsesObjectAtAToolRoutesNameIsReportedAndLeftAlone(t *testing.T) {
	for shape, label := range map[string]string{"unlabelled": "", "other-agent": "11111111-2222-3333-4444-555555555555"} {
		for _, when := range []string{"bound", "unbound", "policy-changed"} {
			t.Run(shape+" "+when, func(t *testing.T) {
				name := "foreign-" + shape + "-" + when
				a, r, old := publishedToolsAgent(t, name)
				next := replaceToolRoute(t, old, label)
				switch when {
				case "unbound":
					mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = nil })
				case "policy-changed":
					if err := k8s.Delete(context.Background(), toolPolicyExists(t, a.Namespace, name)); err != nil {
						t.Fatal(err)
					}
				}

				// The report must outlast the pass that first saw the object.
				for pass := range 3 {
					res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
					if err != nil {
						t.Fatal(err)
					}
					if res.RequeueAfter <= 0 {
						t.Errorf("pass %d: nothing looks again, and deleting the object wakes nobody", pass)
					}
					live := toolRouteExists(t, a.Namespace, name)
					if live == nil || live.UID != next.UID || live.ResourceVersion != next.ResourceVersion || !reflect.DeepEqual(live.Spec, next.Spec) {
						t.Fatalf("pass %d changed or deleted an object that is not this Agent's", pass)
					}
					got := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolNameCollision)
					for _, want := range []string{next.Namespace + "/" + next.Name, "may still send calls to the tool", "delete it as the operator's own identity"} {
						if !strings.Contains(got.Message, want) {
							t.Errorf("pass %d: the message does not say %q: %s", pass, want, got.Message)
						}
					}
					if when == "unbound" && !strings.Contains(got.Message, "tool binding removed") {
						t.Errorf("pass %d: the message does not say why the route had to go: %s", pass, got.Message)
					}
					if tp := liveAgent(t, a).Status.ToolPolicy; tp == nil || tp.RouteUID != old.UID {
						t.Fatalf("pass %d: the record is gone, and with it the report: %+v", pass, tp)
					}
					if when != "policy-changed" && toolPolicyExists(t, a.Namespace, name) == nil {
						t.Fatalf("pass %d deleted the policy that limits the object's calls", pass)
					}
				}

				if err := k8s.Delete(context.Background(), next); err != nil {
					t.Fatal(err)
				}
				reconcileOnce(t, r, a)
				if when == "unbound" {
					if toolPolicyExists(t, a.Namespace, name) != nil || liveAgent(t, a).Status.ToolPolicy != nil {
						t.Fatal("the policy or the record outlived the object that held them")
					}
					return
				}
				route := toolRouteExists(t, a.Namespace, name)
				if route == nil || route.Labels[controller.LabelAgentUID] != string(a.UID) {
					t.Fatal("assayd did not write its own route once the name was free")
				}
				condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
			})
		}
	}
}

// oneToolRouteLeftEvent wants the one Warning that is left to say so once the
// Agent, or its record, is gone.
func oneToolRouteLeftEvent(t *testing.T, rec *events.FakeRecorder, route *gatewayv1.HTTPRoute) {
	t.Helper()
	evs := recorded(rec)
	if n := countReason(evs, controller.ReasonToolNameCollision); n != 1 {
		t.Fatalf("%d Warning Events say that the object was left, want 1: %v", n, evs)
	}
	for _, want := range []string{route.Namespace + "/" + route.Name, "may still send calls to the tool", "delete it as the operator's own identity"} {
		if !strings.Contains(strings.Join(evs, " "), want) {
			t.Errorf("the Event does not say %q: %v", want, evs)
		}
	}
}

// Someone else's object must not keep a deleted Agent, or its namespace.
func TestDeletingTheAgentLeavesSomeoneElsesObjectAtItsToolRoutesName(t *testing.T) {
	const name = "foreign-delete"
	a, r, old := publishedToolsAgent(t, name)
	rec := events.NewFakeRecorder(64)
	r.Recorder = rec
	next := replaceToolRoute(t, old, "")
	if err := k8s.Delete(context.Background(), liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	setHold(t, toolPolicyExists(t, a.Namespace, name), true)
	confirmWithdrawal(t, r, a)
	reconcileOnce(t, r, a)
	if got := recorded(rec); countReason(got, controller.ReasonToolNameCollision) != 0 {
		t.Fatalf("an Event says that the policy is gone while it is held: %v", got)
	}
	setHold(t, toolPolicyExists(t, a.Namespace, name), false)
	reconcileOnce(t, r, a)
	if toolPolicyExists(t, a.Namespace, name) != nil {
		t.Fatal("teardown left the Agent's tool policy")
	}
	oneToolRouteLeftEvent(t, rec, next)
	if live := toolRouteExists(t, a.Namespace, name); live == nil || live.ResourceVersion != next.ResourceVersion {
		t.Fatal("teardown changed or deleted an object that is not this Agent's")
	}
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
		t.Fatalf("someone else's object kept the Agent: %v", err)
	}
}

// A chart that turns the gateway off may name another namespace as well. No new
// route is coming, so the old one is still what there is to report.
func TestSomeoneElsesObjectIsStillReportedWithTheGatewayDisabled(t *testing.T) {
	const name = "foreign-disabled"
	a, r, old := publishedToolsAgent(t, name)
	replaceToolRoute(t, old, "")
	r.Gateway.Enabled = false
	r.Gateway.Namespace = "elsewhere"
	for range 2 {
		reconcileOnce(t, r, a)
		condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolNameCollision)
	}
	if liveAgent(t, a).Status.ToolPolicy == nil || toolPolicyExists(t, a.Namespace, name) == nil {
		t.Fatal("the record or the policy is gone while the object is there")
	}
}

// With several bindings the status adds which Backend a host can reach. That is
// only known of assayd's own route.
func TestTheStatusDoesNotVouchForSomeoneElsesToolRoute(t *testing.T) {
	const name = "foreign-bindings"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "p", name+"-one", "echo"), toolBindingOf("b", "q", name+"-two", "make"))
	next := replaceToolRoute(t, bindingRoute(t, a, "p"), "")
	for _, reason := range []string{controller.ReasonToolNameCollision, controller.ReasonToolAdmissionUnverifiable} {
		if reason == controller.ReasonToolAdmissionUnverifiable {
			r.ToolAttestation = unreadableToolAuthority{}
		}
		reconcileOnce(t, r, a)
		got := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason)
		if strings.Contains(got.Message, name+"-one or nothing") {
			t.Errorf("the status says where someone else's route goes: %s", got.Message)
		}
		if !strings.Contains(got.Message, next.Namespace+"/"+next.Name+" was replaced") {
			t.Errorf("the status does not name the object: %s", got.Message)
		}
	}
	if !toolRouteForwards(bindingRoute(t, a, "q")) {
		t.Error("the other binding stopped serving")
	}
}

// While the authority cannot be read nothing is withdrawn, so a replacement of
// assayd's own may forward to any Backend, and is still not someone else's.
func TestTheStatusOfAnUncheckedToolRouteClaimsNothingOfWhereItLeads(t *testing.T) {
	const name = "unread-bindings"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "p", name+"-one", "echo"), toolBindingOf("b", "q", name+"-two", "make"))
	replaceToolRoute(t, bindingRoute(t, a, "p"), string(a.UID))
	r.ToolAttestation = unreadableToolAuthority{}
	reconcileOnce(t, r, a)
	got := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolAdmissionUnverifiable)
	for _, wrong := range []string{"or nothing", "not this Agent's"} {
		if strings.Contains(got.Message, wrong) {
			t.Errorf("the status says %q of a route it did not check: %s", wrong, got.Message)
		}
	}
}

type unreadableToolAuthority struct{ effectiveToolAttester }

func (unreadableToolAuthority) CheckAuthority(context.Context) controller.ToolAttestationOutcome {
	return controller.OutcomeUnreadable
}

// Where only the policy's name is taken, the route is still assayd's own, and
// the status still says which Backend the host can reach (design 35).
func TestTheStatusVouchesForItsOwnRouteWhereSomeoneElseHoldsThePolicysName(t *testing.T) {
	const name = "foreign-policy"
	a, r := bindingsAgent(t, name, toolBindingOf("a", "p", name+"-one", "echo"), toolBindingOf("b", "q", name+"-two", "make"))
	policy := bindingPolicy(t, a, "p")
	next := policy.DeepCopy()
	if err := k8s.Delete(context.Background(), policy); err != nil {
		t.Fatal(err)
	}
	next.SetResourceVersion("")
	next.SetUID("")
	next.SetLabels(nil)
	if err := k8s.Create(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8s.Delete(context.Background(), next)) })
	reconcileOnce(t, r, a)
	got := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolNameCollision)
	if !strings.Contains(got.Message, name+"-one or nothing") {
		t.Errorf("the status does not say where the host leads: %s", got.Message)
	}
}

// The route the operator recorded is its own whatever its label says now.
func TestARelabelledToolRouteIsStillRemovedWithItsBinding(t *testing.T) {
	const name = "relabelled-unbound"
	a, r, route := publishedToolsAgent(t, name)
	route.Labels[controller.LabelAgentUID] = "11111111-2222-3333-4444-555555555555"
	if err := k8s.Update(context.Background(), route); err != nil {
		t.Fatal(err)
	}
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools = nil })
	reconcileOnce(t, r, a)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if toolRouteExists(t, a.Namespace, name) != nil || liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("removing the binding left the recorded route or the record")
	}
}

// noStatusClient refuses every status write.
type noStatusClient struct{ client.Client }

func (c noStatusClient) Status() client.SubResourceWriter { return noStatusWriter{c.Client.Status()} }

type noStatusWriter struct{ client.SubResourceWriter }

func (noStatusWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("injected status write error")
}

// migratedToolGateway is the operator after gateway.namespace has changed.
func migratedToolGateway(t *testing.T, a *assaydv1alpha1.Agent, name string) (*controller.AgentReconciler, string) {
	t.Helper()
	ctx := context.Background()
	newNS := fmt.Sprintf("gw-foreign-%x", sha256.Sum256([]byte(a.Namespace)))[:30]
	if err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNS}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Create(ctx, &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: suiteGatewayName, Namespace: newNS},
		Spec: gatewayv1.GatewaySpec{GatewayClassName: "agentgateway", Listeners: []gatewayv1.Listener{
			{Name: gatewayv1.SectionName(controller.GatewayListenerName), Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
			{Name: "tools", Port: 8081, Protocol: gatewayv1.HTTPProtocolType},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	mustCreateApprovedBackendIn(t, newNS, name+"-backend", "mcp.example.com", 8080)
	return newGatewayReconciler(newNS, suiteGatewayName), newNS
}

// After gateway.namespace changes, the old name is no longer this Agent's
// concern, and whoever holds it must not keep the Agent from its new route.
func TestSomeoneElsesObjectInTheOldGatewayNamespaceDoesNotHoldTheMigration(t *testing.T) {
	const name = "foreign-migrate"
	ctx := context.Background()
	a, _, old := publishedToolsAgent(t, name)
	next := replaceToolRoute(t, old, "")
	r, newNS := migratedToolGateway(t, a, name)
	rec := events.NewFakeRecorder(64)
	r.Recorder = rec

	// Its policy goes first, and the status write that drops the record fails:
	// the Event waits for the one, and does not repeat because of the other.
	setHold(t, toolPolicyExists(t, a.Namespace, name), true)
	reconcileOnce(t, r, a)
	if got := recorded(rec); countReason(got, controller.ReasonToolNameCollision) != 0 {
		t.Fatalf("an Event says that the policy is gone while it is held: %v", got)
	}
	setHold(t, toolPolicyExists(t, a.Namespace, name), false)
	working := r.Client
	r.Client = noStatusClient{working}
	for range 2 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err == nil {
			t.Fatal("setup: the status was written")
		}
	}
	r.Client = working
	for range 2 {
		reconcileOnce(t, r, a)
	}
	key := client.ObjectKey{Namespace: newNS, Name: old.Name}
	if err := k8s.Get(ctx, key, &gatewayv1.HTTPRoute{}); err != nil {
		t.Fatalf("no route in the new namespace: %v; %s", err, toolReport(t, a))
	}
	if live := toolRouteExists(t, a.Namespace, name); live == nil || live.ResourceVersion != next.ResourceVersion {
		t.Fatal("assayd changed or deleted an object that is not this Agent's")
	}
	if toolPolicyExists(t, a.Namespace, name) != nil {
		t.Fatal("the policy in the old namespace was orphaned")
	}
	oneToolRouteLeftEvent(t, rec, next)
}

// swapToolRoute puts someone else's object at a route's name just before the
// n-th read of it.
type swapToolRoute struct {
	client.Reader
	key  client.ObjectKey
	n    int
	swap func()
}

func (s *swapToolRoute) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok && key == s.key {
		if s.n--; s.n == 0 {
			s.swap()
		}
	}
	return s.Reader.Get(ctx, key, obj, opts...)
}

// After an authority loss a stripped route is deleted at once, so ownership is
// asked of the object that is deleted, not of the one that was stripped.
func TestAnObjectThatTakesTheNameDuringAWithdrawalIsNotDeleted(t *testing.T) {
	const name = "foreign-midpass"
	for n := 1; n <= 2; n++ {
		t.Run(fmt.Sprintf("read %d", n), func(t *testing.T) {
			name := fmt.Sprintf("%s-%d", name, n)
			a, r, old := publishedToolsAgent(t, name)
			var next *gatewayv1.HTTPRoute
			r.Reader = &swapToolRoute{Reader: k8s, key: client.ObjectKeyFromObject(old), n: n, swap: func() {
				next = replaceToolRoute(t, old, "")
				for i := range next.Spec.Rules {
					next.Spec.Rules[i].BackendRefs = nil
				}
				if err := k8s.Update(context.Background(), next); err != nil {
					t.Fatal(err)
				}
			}}
			r.ToolAttestation = lostToolAuthority{}
			for range 2 {
				reconcileOnce(t, r, a)
			}
			if next == nil {
				t.Fatal("setup: the route was not read that often")
			}
			if live := toolRouteExists(t, a.Namespace, name); live == nil || live.ResourceVersion != next.ResourceVersion {
				t.Fatal("assayd changed or deleted an object that is not this Agent's")
			}
		})
	}
}

// Losing the admission authority withdraws every tool route, and a new token
// waits until they are.
func TestToolAuthorityRecoveryWithAReplacedToolRoute(t *testing.T) {
	ctx := context.Background()
	for _, own := range []bool{true, false} {
		name, label := "authority-foreign", ""
		if own {
			name = "authority-own"
		}
		t.Run(name, func(t *testing.T) {
			a, r, old := publishedToolsAgent(t, name)
			if own {
				label = string(a.UID)
			}
			next := replaceToolRoute(t, old, label)
			att := managedAttestation(t, a.Namespace)
			att.CheckAuthority(ctx) // records the loss
			if own {
				// It forwards, and it is assayd's: no token yet.
				if got := att.CheckAuthority(ctx); got != controller.OutcomeLossPending {
					t.Fatalf("a new token while this Agent's replaced route forwards: %v", got)
				}
			}
			r.ToolAttestation = lostToolAuthority{}
			reconcileOnce(t, r, a)
			live := toolRouteExists(t, a.Namespace, name)
			if own && live != nil {
				t.Fatal("the replaced route outlived the authority it was published under")
			}
			if !own && (live == nil || live.ResourceVersion != next.ResourceVersion) {
				t.Fatal("assayd changed or deleted an object that is not this Agent's")
			}
			if !own {
				// The loss is reported as itself, and so is what is in the way.
				got := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolAdmissionNotEffective)
				if !strings.Contains(got.Message, "was replaced by an object that is not this Agent's") {
					t.Errorf("the status does not name the object: %s", got.Message)
				}
			}
			if got := att.CheckAuthority(ctx); got != controller.OutcomeEffective {
				t.Fatalf("no new token once no route of assayd's was left: %v", got)
			}
		})
	}
}
