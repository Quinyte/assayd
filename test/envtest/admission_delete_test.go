// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Quinyte/assayd/internal/compiler"
)

// Design 07 A11 (#177): the six reservations cover DELETE. A DELETE is admitted
// only for an identity the same policy already lets write the object, except in
// a namespace that is being deleted, where it is admitted for anyone so that the
// namespace controller can empty it. Measured here against a real API server:
// the chart's own rendered policies, impersonated identities with every RBAC
// right on the object, so that each refusal below is the policy's.
//
// Mutation coverage, each killed by an assertion (design 07 A11 records the
// runs):
//   - DELETE dropped from every policy's operations: every "refused" row, the
//     collection delete and each terminating row's first check fail
//   - `touched` without the deleting branch: the refusal rows fail on a CEL
//     error about the null object instead of the policy's own denial, and the
//     key set's terminating row is never released
//   - `released` always false: every terminating row fails
//   - `released` without the deletionTimestamp test: the live-namespace refusal
//     rows fail
//   - the `object != null` guards dropped: the rows that must be admitted, and
//     the agent-uid row, fail on the CEL error
//   - `collected` always false: every collector row that must be admitted
//     fails
//   - `collected` without the ownerReferences test, or without the username
//     test: the collector's row with no owner, or the non-writer's owned row,
//     is admitted
//   - the `adoptsOwned` validation dropped: both adoption rows are admitted

// The two usernames the garbage collector deletes as, with and without
// kube-controller-manager's --use-service-account-credentials.
const (
	collectorUser         = "system:serviceaccount:kube-system:generic-garbage-collector"
	controllerManagerUser = "system:kube-controller-manager"
)

// owned gives o an ownerReference, as an owner's controller would, so that the
// garbage collector deletes it when its owner goes. The owner need not exist:
// the API server does not check it.
func owned(o client.Object) client.Object {
	o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap",
		Name: "owner", UID: "0f0e0d0c-0000-0000-0000-0000000000aa"}})
	return o
}

// deleteCase is one DELETE of a fixture that the creator writes first.
type deleteCase struct {
	what   string
	who    client.Client
	obj    client.Object
	refuse bool
}

// expectDeletes writes each fixture as creator, deletes it as the case's
// identity, and checks the outcome: refused by policy, and still there, or
// admitted.
func expectDeletes(t *testing.T, policy string, creator client.Client, cases []deleteCase) {
	t.Helper()
	ctx := context.Background()
	for _, c := range cases {
		if err := creator.Create(ctx, c.obj); err != nil {
			t.Fatalf("%s: write the fixture: %v", c.what, err)
		}
		err := c.who.Delete(ctx, c.obj)
		switch {
		case c.refuse && !refusedBy(err, policy):
			t.Errorf("%s: want a refusal by %s, got %v", c.what, policy, err)
		case !c.refuse && err != nil:
			t.Errorf("%s was refused: %v", c.what, err)
		}
		if c.refuse {
			still := c.obj.DeepCopyObject().(client.Object)
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(c.obj), still); err != nil {
				t.Errorf("%s: the refused DELETE removed the object anyway: %v", c.what, err)
			}
		}
	}
}

// expectReleasedWhenTerminating proves who cannot delete obj while its
// namespace lives, deletes the namespace, and then expects the same DELETE to
// be admitted. envtest runs no namespace controller, so the namespace keeps
// its deletionTimestamp and obj stays in it until someone deletes it. The
// policy reads the namespace from the API server's cache, so the DELETE is
// retried until it sees the deletionTimestamp; a policy that never releases
// fails on the assertion, with its last refusal.
func expectReleasedWhenTerminating(t *testing.T, policy string, who client.Client, obj client.Object) {
	t.Helper()
	ctx := context.Background()
	if err := who.Delete(ctx, obj); !refusedBy(err, policy) {
		t.Fatalf("before its namespace was deleted, %s/%s: want a refusal by %s, got %v",
			obj.GetNamespace(), obj.GetName(), policy, err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: obj.GetNamespace()}}
	if err := k8s.Delete(ctx, ns); err != nil {
		t.Fatalf("delete namespace %s: %v", ns.Name, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		last = who.Delete(ctx, obj)
		if last == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Errorf("in terminating namespace %s, the DELETE of %s was still refused: %v",
		ns.Name, obj.GetName(), last)
}

func TestTheKeySetReservationCoversDelete(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	ending := scopedNamespace(t, nsName(t, "-end"), scope, true)
	policy := installReservation(t, "assayd-api-keys", scope)
	grantWriters(t, scope, []string{run, ending}, renderedOperator, intruder, collectorUser, controllerManagerUser)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asAdmin := as(t, "assayd-envtest-key-admin", "system:masters")
	asCollector := as(t, collectorUser)
	asControllerManager := as(t, controllerManagerUser)
	untilEnforced(t, policy, func() (client.Object, error) {
		cm := keySet(run, "", compiler.APIKeySourceValue)
		return cm, asIntruder.Create(ctx, cm)
	})

	named := func(name string) *corev1.ConfigMap { return keySet(run, name, compiler.APIKeySourceValue) }
	plain := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: run, Name: "unlabelled"}}
	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a non-writer deleting a key set", asIntruder, named("by-intruder"), true},
		{"a non-writer deleting a key set under another label value", asIntruder, keySet(run, "other-value", "e2e"), true},
		{"the operator deleting a key set", asOperator, named("by-operator"), false},
		{"an administrator (apiKeyWriters' default group) deleting a key set", asAdmin, named("by-admin"), false},
		{"a non-writer deleting an unlabelled ConfigMap", asIntruder, plain, false},
		{"the garbage collector deleting an owned key set", asCollector, owned(named("collected")), false},
		{"kube-controller-manager deleting an owned key set", asControllerManager, owned(named("collected-kcm")), false},
		{"the garbage collector deleting a key set with no owner", asCollector, named("unowned"), true},
		{"a non-writer deleting an owned key set", asIntruder, owned(named("owned-intruder")), true},
	})

	// deletecollection is admitted item by item: a non-writer's collection
	// delete is refused, and leaves every key set in place.
	for _, n := range []string{"coll-a", "coll-b"} {
		if err := asOperator.Create(ctx, named(n)); err != nil {
			t.Fatal(err)
		}
	}
	err := asIntruder.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(run),
		client.HasLabels{compiler.APIKeySourceLabel})
	if !refusedBy(err, policy) {
		t.Errorf("a non-writer's collection delete of key sets: want a refusal by %s, got %v", policy, err)
	}
	for _, n := range []string{"coll-a", "coll-b"} {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: run, Name: n}, &corev1.ConfigMap{}); err != nil {
			t.Errorf("key set %s is gone after a refused collection delete: %v", n, err)
		}
	}
	if err := asAdmin.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(run),
		client.HasLabels{compiler.APIKeySourceLabel}); err != nil {
		t.Errorf("an administrator's collection delete of key sets was refused: %v", err)
	}

	// Adoption: a non-writer's own ConfigMap, owned by an object the non-writer
	// may delete, must not become a key set with that reference, or the
	// non-writer deletes it through the garbage collector.
	adopted := owned(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: run, Name: "adopted"}})
	if err := asIntruder.Create(ctx, adopted); err != nil {
		t.Fatalf("a non-writer writing an unlabelled, owned ConfigMap: %v", err)
	}
	label := func(drop bool) error {
		var cm corev1.ConfigMap
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(adopted), &cm); err != nil {
			return err
		}
		cm.Labels = map[string]string{compiler.APIKeySourceLabel: compiler.APIKeySourceValue}
		if drop {
			cm.OwnerReferences = nil
		}
		return asAdmin.Update(ctx, &cm)
	}
	if err := label(false); !refusedBy(err, policy) {
		t.Errorf("a writer labelling an owned ConfigMap as a key set: want a refusal by %s, got %v", policy, err)
	}
	if err := label(true); err != nil {
		t.Errorf("a writer labelling the same ConfigMap while dropping its ownerReference was refused: %v", err)
	}

	gone := keySet(ending, "doomed", compiler.APIKeySourceValue)
	if err := asOperator.Create(ctx, gone); err != nil {
		t.Fatal(err)
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, gone)
}

func TestTheRunNamespacePolicyReservationCoversDelete(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	plain := scopedNamespace(t, nsName(t, "-plain"), scope, false)
	ending := scopedNamespace(t, nsName(t, "-end"), scope, true)
	policy := installReservation(t, "assayd-gateway-policies", scope)
	grantWriters(t, scope, []string{run, plain, ending}, renderedOperator, intruder, collectorUser)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asAdmin := as(t, "assayd-envtest-policy-admin", "system:masters")
	asCollector := as(t, collectorUser)

	authPolicy := func(ns, agent string) *unstructured.Unstructured {
		p, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: agent, AgentNamespace: "payments",
			AgentUID: "0f0e0d0c-0000-0000-0000-000000000001", RunNamespace: ns})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	n := 0
	untilEnforced(t, policy, func() (client.Object, error) {
		n++
		p := authPolicy(run, "probe"+strings.Repeat("x", n%3))
		return p, asIntruder.Create(ctx, p)
	})

	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a non-operator deleting the operator's policy", asIntruder, authPolicy(run, "by-intruder"), true},
		{"an administrator deleting the operator's policy", asAdmin, authPolicy(run, "by-admin"), true},
		{"the operator deleting its policy", asOperator, authPolicy(run, "by-operator"), false},
		{"a non-operator deleting a policy outside a run namespace", asIntruder, authPolicy(plain, "plain"), false},
		{"the garbage collector deleting an owned policy", asCollector, owned(authPolicy(run, "collected")), false},
		{"the garbage collector deleting a policy with no owner", asCollector, authPolicy(run, "unowned"), true},
		{"a non-operator deleting an owned policy", asIntruder, owned(authPolicy(run, "owned-intruder")), true},
	})

	// The release is for DELETE alone: in the same terminating namespace a
	// non-operator still cannot rewrite the policy it may now delete.
	kept := authPolicy(ending, "kept")
	doomed := authPolicy(ending, "doomed")
	for _, p := range []*unstructured.Unstructured{kept, doomed} {
		if err := asOperator.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, doomed)
	rewritten := authPolicy(ending, "kept")
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(kept), rewritten); err != nil {
		t.Fatal(err)
	}
	rewritten.SetLabels(nil)
	if err := asIntruder.Update(ctx, rewritten); !refusedBy(err, policy) {
		t.Errorf("in a terminating namespace a non-operator rewrote the operator's policy: %v", err)
	}
}

func TestTheRunNamespaceRouteReservationCoversDelete(t *testing.T) {
	scope := nsName(t, "")
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	plain := scopedNamespace(t, nsName(t, "-plain"), scope, false)
	ending := scopedNamespace(t, nsName(t, "-end"), scope, true)
	policy := installRunNamespaceRouteReservation(t, scope)
	grantWriters(t, scope, []string{run, plain, ending}, renderedOperator, intruder, sentinelUser, collectorUser)
	waitForSentinel(t, policy, run)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asCollector := as(t, collectorUser)

	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a non-operator deleting an HTTPRoute in a run namespace", asIntruder, httpRouteInRunNS(run, "by-intruder"), true},
		{"a non-operator deleting a GRPCRoute in a run namespace", asIntruder, grpcRouteInRunNS(run, "grpc-intruder"), true},
		{"the operator deleting an HTTPRoute in a run namespace", asOperator, httpRouteInRunNS(run, "by-operator"), false},
		{"a non-operator deleting a route outside a run namespace", asIntruder, httpRouteInRunNS(plain, "plain"), false},
		{"the garbage collector deleting an owned route", asCollector, owned(httpRouteInRunNS(run, "collected")), false},
		{"the garbage collector deleting a route with no owner", asCollector, httpRouteInRunNS(run, "unowned"), true},
		{"a non-operator deleting an owned route", asIntruder, owned(httpRouteInRunNS(run, "owned-intruder")), true},
	})

	doomed := httpRouteInRunNS(ending, "doomed")
	if err := asOperator.Create(context.Background(), doomed); err != nil {
		t.Fatal(err)
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, doomed)
}

func TestTheGatewayRouteReservationCoversDelete(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	tools := scopedNamespace(t, nsName(t, "-tools"), scope, false)
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)
	ending := scopedNamespace(t, nsName(t, "-end"), scope, false)
	policy := installRouteReservation(t, scope,
		"--set", "gateway.namespace="+gw,
		"--set", "admission.toolRouteWriters.users={"+toolAuthor+"}")
	grantWriters(t, scope, []string{tools, gw, ending}, renderedOperator, toolAuthor, intruder, collectorUser)
	asAuthor := as(t, toolAuthor)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asCollector := as(t, collectorUser)
	n := 0
	untilEnforced(t, policy, func() (client.Object, error) {
		n++
		r := httpRoute(tools, "probe-"+strings.Repeat("x", n%3+1), []string{toolHost}, parent(gw, "assayd", "tools", 0))
		return r, asIntruder.Create(ctx, r)
	})

	onTools := parent(gw, "assayd", "tools", 0)
	onHTTP := parent(gw, "assayd", "http", 0)
	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a tool route writer deleting a route on `tools`", asAuthor,
			httpRoute(tools, "author-tools", []string{toolHost}, onTools), false},
		{"a tool route writer deleting a serving route on `http`", asAuthor,
			httpRoute(tools, "author-http", []string{servingHost}, onHTTP), true},
		{"a tool route writer deleting a route that names no sectionName", asAuthor,
			httpRoute(tools, "author-every", []string{toolHost}, parent(gw, "assayd", "", 0)), true},
		{"a non-writer deleting a route on `tools`", asIntruder,
			httpRoute(tools, "intruder-tools", []string{toolHost}, onTools), true},
		{"a non-writer deleting a GRPCRoute on `tools`", asIntruder,
			grpcRoute(tools, "intruder-grpc", []string{toolHost}, onTools), true},
		{"a non-writer deleting a serving route on `http`", asIntruder,
			httpRoute(tools, "intruder-http", []string{servingHost}, onHTTP), true},
		{"the operator deleting a serving route on `http`", asOperator,
			httpRoute(tools, "operator-http", []string{servingHost}, onHTTP), false},
		{"a non-writer deleting a route to another Gateway", asIntruder,
			httpRoute(tools, "elsewhere", []string{servingHost}, parent(gw, "elsewhere", "http", 0)), false},
		{"the garbage collector deleting an owned serving route", asCollector,
			owned(httpRoute(tools, "collected", []string{servingHost}, onHTTP)), false},
		{"the garbage collector deleting a serving route with no owner", asCollector,
			httpRoute(tools, "unowned", []string{servingHost}, onHTTP), true},
		{"a non-writer deleting an owned serving route", asIntruder,
			owned(httpRoute(tools, "owned-intruder", []string{servingHost}, onHTTP)), true},
	})

	// Adoption: a route off the Gateway, owned by an object a non-writer may
	// delete, must not be attached with that reference.
	adopted := owned(httpRoute(tools, "adopted", []string{toolHost}, parent(gw, "elsewhere", "tools", 0)))
	if err := asIntruder.Create(ctx, adopted); err != nil {
		t.Fatalf("a non-writer writing an unattached, owned route: %v", err)
	}
	attach := func(drop bool) error {
		u := httpRoute(tools, "adopted", nil)
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(adopted), u); err != nil {
			return err
		}
		if err := unstructured.SetNestedSlice(u.Object, []any{onTools}, "spec", "parentRefs"); err != nil {
			return err
		}
		if drop {
			u.SetOwnerReferences(nil)
		}
		return asAuthor.Update(ctx, u)
	}
	if err := attach(false); !refusedBy(err, policy) {
		t.Errorf("a tool route writer attaching an owned route: want a refusal by %s, got %v", policy, err)
	}
	if err := attach(true); err != nil {
		t.Errorf("a tool route writer attaching the same route while dropping its ownerReference was refused: %v", err)
	}

	doomed := httpRoute(ending, "doomed", []string{servingHost}, onHTTP)
	if err := asOperator.Create(ctx, doomed); err != nil {
		t.Fatal(err)
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, doomed)
}

func TestTheToolObjectReservationCoversDelete(t *testing.T) {
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)
	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw}, renderedOperator, intruder, sentinelUser, collectorUser)
	waitForToolObjectsSentinel(t, policy, gw)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asCollector := as(t, collectorUser)

	// A policy with an unmanaged name is reserved by what it targets: on a
	// DELETE only the stored targetRefs say so.
	targetsManaged := toolPolicy(gw, "targets-managed")
	if err := unstructured.SetNestedSlice(targetsManaged.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": "pricer-0123456789-tools",
	}}, "spec", "targetRefs"); err != nil {
		t.Fatal(err)
	}
	uidLabelled := toolRoute(gw, "labelled", []string{"mcp.example.test"})
	uidLabelled.SetLabels(map[string]string{"assayd.dev/agent-uid": "0f0e0d0c-0000-0000-0000-000000000001"})
	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a non-operator deleting a route with a managed name", asIntruder,
			managedToolRoute(gw, "pricer", "0123456789", []string{"mcp.example.test"}), true},
		{"a non-operator deleting a route with a tools hostname", asIntruder,
			toolRoute(gw, "hosted", []string{"pricer.payments.tools.assayd.internal"}), true},
		{"a non-operator deleting a GRPCRoute with a tools hostname", asIntruder,
			toolGRPCRoute(gw, "grpc-hosted", []string{"pricer.payments.tools.assayd.internal"}), true},
		{"a non-operator deleting a route carrying the agent-uid label", asIntruder, uidLabelled, true},
		{"a non-operator deleting a policy with a managed name", asIntruder,
			managedToolPolicy(gw, "pricer", "0123456789"), true},
		{"a non-operator deleting a policy whose targetRefs name a managed route", asIntruder,
			targetsManaged, true},
		{"a non-operator deleting a policy that targets an unmanaged route", asIntruder,
			toolPolicy(gw, "targets-unmanaged"), false},
		{"the operator deleting its managed route", asOperator,
			managedToolRoute(gw, "billing", "abcdef0123", []string{"mcp.example.test"}), false},
		{"a non-operator deleting an unmanaged route", asIntruder,
			toolRoute(gw, "unmanaged", []string{"mcp.example.test"}), false},
		{"the garbage collector deleting an owned managed route", asCollector,
			owned(managedToolRoute(gw, "collected", "1111111111", []string{"mcp.example.test"})), false},
		{"the garbage collector deleting a managed route with no owner", asCollector,
			managedToolRoute(gw, "unowned", "2222222222", []string{"mcp.example.test"}), true},
		{"a non-operator deleting an owned managed route", asIntruder,
			owned(managedToolRoute(gw, "owned", "3333333333", []string{"mcp.example.test"})), true},
	})

	doomed := managedToolRoute(gw, "doomed", "0a0b0c0d0e", []string{"mcp.example.test"})
	if err := asOperator.Create(context.Background(), doomed); err != nil {
		t.Fatal(err)
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, doomed)
}

func TestTheBackendReservationCoversDelete(t *testing.T) {
	scope := nsName(t, "")
	ns := scopedNamespace(t, nsName(t, "-be"), scope, false)
	ending := scopedNamespace(t, nsName(t, "-end"), scope, false)
	policy := installBackendReservation(t, scope)
	grantBackendWriters(t, scope, []string{ns, ending}, renderedOperator, intruder, sentinelUser, collectorUser)
	waitForBackendSentinel(t, policy, ns)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asCollector := as(t, collectorUser)
	asAdmin := as(t, "assayd-envtest-backend-admin", "system:masters")

	expectDeletes(t, policy, asOperator, []deleteCase{
		{"a non-writer deleting a Backend", asIntruder, agentgatewayBackend(ns, "by-intruder"), true},
		{"the operator deleting a Backend", asOperator, agentgatewayBackend(ns, "by-operator"), false},
		{"an administrator (backendWriters' default group) deleting a Backend", asAdmin,
			agentgatewayBackend(ns, "by-admin"), false},
		{"the garbage collector deleting an owned Backend", asCollector,
			owned(agentgatewayBackend(ns, "collected")), false},
		{"the garbage collector deleting a Backend with no owner", asCollector,
			agentgatewayBackend(ns, "unowned"), true},
		{"a non-writer deleting an owned Backend", asIntruder,
			owned(agentgatewayBackend(ns, "owned-intruder")), true},
	})

	doomed := agentgatewayBackend(ending, "doomed")
	if err := asOperator.Create(context.Background(), doomed); err != nil {
		t.Fatal(err)
	}
	expectReleasedWhenTerminating(t, policy, asIntruder, doomed)
}
