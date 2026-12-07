// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 07 A8: HTTPRoute and GRPCRoute in run namespaces are reserved to the
// operator. A route in a run namespace can reach an Agent's revision Service
// with no <agent>-auth. Measured against a real API server, with the chart's
// own rendered `assayd-run-namespace-routes`.
//
// The rendered policy selects namespaces labelled assayd.dev/run-namespace: "true".
// Here it also gains a label only this test's namespaces carry, ANDed with the
// chart's selector, so that it does not reach the routes in run namespaces
// other tests create as admin.

const (
	// Fragment of the validation's message
	notOperatorInRunNS = "authored by the assayd operator only"

	// Canary identity used ONLY for readiness probing. Never used in actual tests.
	canaryProbeUser = "canary-envtest-probe"
)

// installRunNamespaceRouteReservation applies the chart's assayd-run-namespace-routes,
// rendered with helmArgs, under a name of this test's, narrowed to namespaces carrying scope.
func installRunNamespaceRouteReservation(t *testing.T, scope string, helmArgs ...string) string {
	t.Helper()
	ctx := context.Background()
	const name = "assayd-run-namespace-routes"
	docs := renderedAdmission(t, helmArgs...)
	pol, bind := docs["ValidatingAdmissionPolicy/"+name], docs["ValidatingAdmissionPolicyBinding/"+name]
	if pol == nil || bind == nil {
		t.Fatalf("the chart renders no policy and binding named %s", name)
	}
	pol, bind = pol.DeepCopy(), bind.DeepCopy()
	// The rendered policy already has namespaceSelector with assayd.dev/run-namespace: "true".
	// Add our scope label to it.
	sel, _, _ := unstructured.NestedStringMap(pol.Object, "spec", "matchConstraints", "namespaceSelector", "matchLabels")
	if sel["assayd.dev/run-namespace"] != "true" {
		t.Fatalf("the rendered %s no longer selects run namespaces: %v", name, sel)
	}
	sel[scopeLabel] = scope
	if err := unstructured.SetNestedStringMap(pol.Object, sel, "spec", "matchConstraints", "namespaceSelector", "matchLabels"); err != nil {
		t.Fatal(err)
	}
	unique := scope + "-run-namespace-routes"
	pol.SetName(unique)
	bind.SetName(unique)
	if err := unstructured.SetNestedField(bind.Object, unique, "spec", "policyName"); err != nil {
		t.Fatal(err)
	}
	for _, o := range []*unstructured.Unstructured{pol, bind} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatalf("install %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		o := o
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), o) })
	}
	return unique
}

// installRunNSCanaryPolicy installs a test-only canary policy that ALWAYS refuses
// the canaryProbeUser identity. This provides an INDEPENDENT readiness signal:
// when the canary refuses a request, we know the namespace selector, resource
// rules, and policy binding are all working - regardless of mutations to the
// main policy's operator check.
func installRunNSCanaryPolicy(t *testing.T, scope string) string {
	t.Helper()
	ctx := context.Background()
	unique := scope + "-runns-canary"

	// The canary policy matches the same resources and namespaces as the main policy,
	// but has a simple expression that always refuses the canary user.
	pol := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]any{"name": unique},
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{
						"assayd.dev/run-namespace": "true",
						scopeLabel:                 scope,
					},
				},
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{"gateway.networking.k8s.io"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE"},
					"resources":   []any{"httproutes"},
				}},
			},
			"validations": []any{map[string]any{
				"expression": "request.userInfo.username != '" + canaryProbeUser + "'",
				"message":    "canary readiness probe",
				"reason":     "Forbidden",
			}},
		},
	}}
	bind := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   map[string]any{"name": unique},
		"spec": map[string]any{
			"policyName":        unique,
			"validationActions": []any{"Deny"},
		},
	}}

	for _, o := range []*unstructured.Unstructured{pol, bind} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatalf("install canary %s %s: %v", o.GetKind(), o.GetName(), err)
		}
		o := o
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), o) })
	}
	return unique
}

// waitForRunNSPolicyViaCanary waits for policies to be enforced by checking
// that the canary user is refused. The canary user is not an operator,
// so EITHER the main policy OR the canary policy will refuse them once enforced.
// This is INDEPENDENT of mutations to the main policy's operator check because:
// - If operator=true (bypass): main policy passes, canary policy refuses
// - If operator=false (block all): main policy refuses, canary policy refuses
// Either way, the canary is refused, proving policy infrastructure works.
func waitForRunNSPolicyViaCanary(t *testing.T, canaryPolicy, ns string) {
	t.Helper()
	ctx := context.Background()
	asCanary := as(t, canaryProbeUser)
	// Wait until the canary is refused by ANY policy (main or canary)
	untilRefused(t, func() (client.Object, error) {
		r := httpRouteInRunNS(ns, "canary-probe")
		return r, asCanary.Create(ctx, r)
	})
}

// grantRouteWritersInNS gives each user every verb on HTTPRoutes and GRPCRoutes in each namespace.
func grantRouteWritersInNS(t *testing.T, scope string, namespaces []string, users ...string) {
	t.Helper()
	ctx := context.Background()
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: scope + "-runns-route-writer"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"httproutes", "grpcroutes"}, Verbs: []string{"*"}},
		}}
	if err := k8s.Create(ctx, role); err != nil {
		t.Fatalf("create role: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), role) })
	var subjects []rbacv1.Subject
	for _, u := range users {
		subjects = append(subjects, rbacv1.Subject{Kind: "User", Name: u})
	}
	for _, ns := range namespaces {
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "runns-route-writers", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
			Subjects: subjects}
		if err := k8s.Create(ctx, rb); err != nil {
			t.Fatalf("bind route writers in %s: %v", ns, err)
		}
	}
}

func httpRouteInRunNS(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{
				"name": "some-gateway", "namespace": "some-ns", "sectionName": "tools",
			}},
			"hostnames": []any{"mcp.example.test"},
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": "backend", "port": int64(8080)}},
			}},
		},
	}}
}

func grpcRouteInRunNS(ns, name string) *unstructured.Unstructured {
	r := httpRouteInRunNS(ns, name)
	r.SetKind("GRPCRoute")
	return r
}

// TestNonOperatorRoutesAreRefusedInRunNamespaces tests that non-operators cannot
// create routes in run namespaces.
//
// Mutation coverage (each assertion-killed, not timeout-killed):
// - (a) Allow non-operators (operator=true) → HTTPRoute/GRPCRoute CREATE assertions FAIL
// - (b) Refuse operator (operator=false) → operator-allowed assertion FAILS
// - Drop touched check → GC finalizer removal refused
func TestNonOperatorRoutesAreRefusedInRunNamespaces(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	// Run namespace - policy applies
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	// Non-run namespace - policy does not apply (control)
	tools := scopedNamespace(t, nsName(t, "-tools"), scope, false)

	policy := installRunNamespaceRouteReservation(t, scope)
	canary := installRunNSCanaryPolicy(t, scope)
	grantRouteWritersInNS(t, scope, []string{run, tools},
		renderedOperator, toolAuthor, intruder, gcUser, canaryProbeUser)

	asToolAuthor := as(t, toolAuthor)
	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asGC := as(t, gcUser)

	// INDEPENDENT readiness probe: the canary policy always refuses canaryProbeUser,
	// regardless of mutations to the main policy's operator check.
	waitForRunNSPolicyViaCanary(t, canary, run)

	// In run namespace: non-operator HTTPRoute is refused
	// MUTATION (a): operator=true → this assertion FAILS (not a timeout)
	if err := asIntruder.Create(ctx, httpRouteInRunNS(run, "intruder-http")); !refusedWith(err, policy, notOperatorInRunNS) {
		t.Errorf("intruder created an HTTPRoute in a run namespace: %v", err)
	}

	// In run namespace: toolRouteWriters identity is ALSO refused (this is NOT about tool route writers)
	if err := asToolAuthor.Create(ctx, httpRouteInRunNS(run, "toolauthor-http")); !refusedWith(err, policy, notOperatorInRunNS) {
		t.Errorf("a tool route writer created an HTTPRoute in a run namespace: %v", err)
	}

	// In run namespace: non-operator GRPCRoute is refused
	// MUTATION (a): operator=true → this assertion FAILS
	if err := asIntruder.Create(ctx, grpcRouteInRunNS(run, "intruder-grpc")); !refusedWith(err, policy, notOperatorInRunNS) {
		t.Errorf("intruder created a GRPCRoute in a run namespace: %v", err)
	}

	// In run namespace: operator HTTPRoute is allowed
	// MUTATION (b): operator=false → this assertion FAILS
	if err := asOperator.Create(ctx, httpRouteInRunNS(run, "operator-http")); err != nil {
		t.Errorf("the operator was refused from creating an HTTPRoute in a run namespace: %v", err)
	}

	// In run namespace: operator GRPCRoute is allowed
	// MUTATION (b): operator=false → this assertion FAILS
	if err := asOperator.Create(ctx, grpcRouteInRunNS(run, "operator-grpc")); err != nil {
		t.Errorf("the operator was refused from creating a GRPCRoute in a run namespace: %v", err)
	}

	// CONTROL: In non-run (tools) namespace: anyone can create (this policy doesn't apply)
	if err := asToolAuthor.Create(ctx, httpRouteInRunNS(tools, "toolauthor-tools")); err != nil {
		t.Errorf("a tool author was refused from creating an HTTPRoute in a non-run namespace: %v", err)
	}

	// GC finalizer removal in run namespace is allowed (even by a non-operator)
	// MUTATION: Drop touched check → this assertion FAILS
	owned := httpRouteInRunNS(run, "gc-test")
	if err := asOperator.Create(ctx, owned); err != nil {
		t.Fatalf("create HTTPRoute for GC test: %v", err)
	}
	var got unstructured.Unstructured
	got.SetGroupVersionKind(owned.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(owned), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers([]string{"foregroundDeletion"})
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Fatalf("add finalizer: %v", err)
	}
	// Foreground delete
	if err := k8s.Delete(ctx, &got, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Fatalf("foreground-delete the route: %v", err)
	}
	// Re-read and have GC remove the finalizer
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(owned), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers(nil)
	if err := asGC.Update(ctx, &got); err != nil {
		t.Fatalf("the garbage collector could not finish a foreground delete: %v", err)
	}
}

// TestRouteUpdateInRunNamespaceIsReserved tests that substantive updates to both
// HTTPRoute and GRPCRoute in run namespaces are reserved to operators.
// Table-driven over both route kinds to catch mutations that target only one kind.
//
// Mutation coverage:
// - Allow every GRPCRoute UPDATE → GRPCRoute spec update passes, test fails
func TestRouteUpdateInRunNamespaceIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	policy := installRunNamespaceRouteReservation(t, scope)
	canary := installRunNSCanaryPolicy(t, scope)
	grantRouteWritersInNS(t, scope, []string{run}, renderedOperator, intruder, gcUser, canaryProbeUser)

	asOperator := as(t, renderedOperator)
	asIntruder := as(t, intruder)
	asGC := as(t, gcUser)

	// INDEPENDENT readiness probe via canary
	waitForRunNSPolicyViaCanary(t, canary, run)

	// Test both route kinds
	for _, kind := range []struct {
		name   string
		create func(ns, name string) *unstructured.Unstructured
	}{
		{"HTTPRoute", httpRouteInRunNS},
		{"GRPCRoute", grpcRouteInRunNS},
	} {
		t.Run(kind.name, func(t *testing.T) {
			// Create a route as operator
			route := kind.create(run, "update-"+strings.ToLower(kind.name))
			if err := asOperator.Create(ctx, route); err != nil {
				t.Fatalf("create %s: %v", kind.name, err)
			}

			// Table-driven substantive update tests
			for _, tc := range []struct {
				name   string
				mutate func(*unstructured.Unstructured)
			}{
				{"spec", func(u *unstructured.Unstructured) {
					_ = unstructured.SetNestedStringSlice(u.Object, []string{"new.example.test"}, "spec", "hostnames")
				}},
				{"labels", func(u *unstructured.Unstructured) {
					u.SetLabels(map[string]string{"new": "label"})
				}},
				{"annotations", func(u *unstructured.Unstructured) {
					u.SetAnnotations(map[string]string{"new": "annotation"})
				}},
				{"finalizer", func(u *unstructured.Unstructured) {
					u.SetFinalizers([]string{"example.com/stall"})
				}},
				{"ownerReference", func(u *unstructured.Unstructured) {
					u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap",
						Name: "gone", UID: "0f0e0d0c-0000-0000-0000-00000000dead"}})
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var got unstructured.Unstructured
					got.SetGroupVersionKind(route.GroupVersionKind())
					if err := k8s.Get(ctx, client.ObjectKeyFromObject(route), &got); err != nil {
						t.Fatal(err)
					}
					tc.mutate(&got)
					// MUTATION: Allow every GRPCRoute UPDATE → this passes for GRPCRoute, test fails
					if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notOperatorInRunNS) {
						t.Errorf("a non-operator updated a %s's %s in a run namespace: %v", kind.name, tc.name, err)
					}
				})
			}

			// The operator CAN update
			var got unstructured.Unstructured
			got.SetGroupVersionKind(route.GroupVersionKind())
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(route), &got); err != nil {
				t.Fatal(err)
			}
			_ = unstructured.SetNestedStringSlice(got.Object, []string{"operator.example.test"}, "spec", "hostnames")
			if err := asOperator.Update(ctx, &got); err != nil {
				t.Errorf("the operator was refused from updating a %s in a run namespace: %v", kind.name, err)
			}

			// GC can remove finalizers (the finalizer-removal path)
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(route), &got); err != nil {
				t.Fatal(err)
			}
			got.SetFinalizers([]string{"test-finalizer"})
			if err := asOperator.Update(ctx, &got); err != nil {
				t.Fatalf("add finalizer for GC test: %v", err)
			}
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(route), &got); err != nil {
				t.Fatal(err)
			}
			got.SetFinalizers(nil)
			if err := asGC.Update(ctx, &got); err != nil {
				t.Errorf("GC could not remove a finalizer from a %s in a run namespace: %v", kind.name, err)
			}
		})
	}
}
