// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 07 A8: AgentgatewayBackends are reserved to the operator and
// admission.backendWriters. Measured against a real API server, with the
// chart's own rendered `assayd-gateway-backends`, for each identity the rule
// names.
//
// The rendered policy is cluster-wide: a backend in any namespace can name a
// cross-namespace static host. It gains a namespaceSelector here, matching a
// label only this test's namespaces carry, so that it does not reach the
// backends the rest of this package might write as admin. Its CEL, resource
// rules and operations are applied exactly as rendered. The chart test pins
// that it is cluster-wide (test/chart).

const (
	backendAuthor      = "assayd-envtest-backend-author"
	backendGroupMember = "assayd-envtest-backend-group-member"
	backendGroup       = "assayd-envtest:backend-writers"

	// Fragment of the validation's message, so that each refusal below is
	// evidence about the rule that made it and not only the policy.
	notABackendWriter = "reserved to the assayd operator and to admission.backendWriters"

	// Canary identity used ONLY for readiness probing. Never used in actual tests.
	backendCanaryUser = "canary-envtest-backend-probe"
)

// installBackendReservation applies the chart's assayd-gateway-backends, rendered
// with helmArgs, under a name of this test's, narrowed to namespaces carrying scope.
func installBackendReservation(t *testing.T, scope string, helmArgs ...string) string {
	t.Helper()
	ctx := context.Background()
	const name = "assayd-gateway-backends"
	docs := renderedAdmission(t, helmArgs...)
	pol, bind := docs["ValidatingAdmissionPolicy/"+name], docs["ValidatingAdmissionPolicyBinding/"+name]
	if pol == nil || bind == nil {
		t.Fatalf("the chart renders no policy and binding named %s", name)
	}
	pol, bind = pol.DeepCopy(), bind.DeepCopy()
	// Add a namespaceSelector to narrow to test namespaces (the rendered policy is cluster-wide)
	if err := unstructured.SetNestedStringMap(pol.Object, map[string]string{scopeLabel: scope},
		"spec", "matchConstraints", "namespaceSelector", "matchLabels"); err != nil {
		t.Fatal(err)
	}
	unique := scope + "-gateway-backends"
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

// installBackendCanaryPolicy installs a test-only canary policy that ALWAYS refuses
// the backendCanaryUser identity. This provides an INDEPENDENT readiness signal.
func installBackendCanaryPolicy(t *testing.T, scope string) string {
	t.Helper()
	ctx := context.Background()
	unique := scope + "-backend-canary"

	pol := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]any{"name": unique},
		"spec": map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{
				"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{scopeLabel: scope},
				},
				"resourceRules": []any{map[string]any{
					"apiGroups":   []any{"agentgateway.dev"},
					"apiVersions": []any{"*"},
					"operations":  []any{"CREATE"},
					"resources":   []any{"agentgatewaybackends"},
				}},
			},
			"validations": []any{map[string]any{
				"expression": "request.userInfo.username != '" + backendCanaryUser + "'",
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

// waitForBackendPolicyViaCanary waits for policies to be enforced by checking
// that the canary user is refused. The canary user is not in backendWriters,
// so EITHER the main policy OR the canary policy will refuse them once enforced.
// This is INDEPENDENT of mutations to the main policy's writer check because:
// - If writer=true (bypass): main policy passes, canary policy refuses
// - If writer=false (block all): main policy refuses, canary policy refuses
// Either way, the canary is refused, proving policy infrastructure works.
func waitForBackendPolicyViaCanary(t *testing.T, canaryPolicy, ns string) {
	t.Helper()
	ctx := context.Background()
	asCanary := as(t, backendCanaryUser)
	// Wait until the canary is refused by ANY policy (main or canary)
	untilRefused(t, func() (client.Object, error) {
		b := agentgatewayBackend(ns, "canary-probe")
		return b, asCanary.Create(ctx, b)
	})
}

// grantBackendWriters gives each user every verb on AgentgatewayBackends in each namespace.
func grantBackendWriters(t *testing.T, scope string, namespaces []string, users ...string) {
	t.Helper()
	ctx := context.Background()
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: scope + "-backend-writer"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaybackends"}, Verbs: []string{"*"}},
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
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "backend-writers", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
			Subjects: subjects}
		if err := k8s.Create(ctx, rb); err != nil {
			t.Fatalf("bind backend writers in %s: %v", ns, err)
		}
	}
}

func agentgatewayBackend(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayBackend",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{"mcp": map[string]any{
			"sessionRouting": "Stateless",
			"targets": []any{map[string]any{
				"name": "fixture",
				"selector": map[string]any{
					"services": map[string]any{
						"matchLabels": map[string]any{"app": "mcpserver"},
					},
				},
			}},
		}},
	}}
}

// TestOnlyOperatorAndBackendWritersCreateBackends tests that only operators and
// backendWriters identities can create Backends. Uses the chart's DEFAULT
// backendWriters.groups (system:masters).
//
// Mutation coverage (each assertion-killed, not timeout-killed):
// - (a) Allow non-writers (writer=true) → intruder CREATE assertion FAILS
// - (b) Refuse backendWriters (writer=false) → system:masters CREATE assertion FAILS
// - Drop touched check → GC finalizer removal refused
func TestOnlyOperatorAndBackendWritersCreateBackends(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	// Test in both run and non-run namespaces (policy applies cluster-wide)
	run := scopedNamespace(t, nsName(t, "-run"), scope, true)
	plain := scopedNamespace(t, nsName(t, "-plain"), scope, false)
	// Use DEFAULT values - don't override backendWriters, so system:masters is included
	policy := installBackendReservation(t, scope)
	canary := installBackendCanaryPolicy(t, scope)
	// Grant RBAC to everyone we test - all identities need RBAC grants
	grantBackendWriters(t, scope, []string{run, plain},
		renderedOperator, intruder, gcUser, "assayd-envtest-backend-admin", backendCanaryUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asGC := as(t, gcUser)
	// system:masters is in the default backendWriters.groups
	asAdmin := as(t, "assayd-envtest-backend-admin", "system:masters")

	// INDEPENDENT readiness probe: the canary policy always refuses backendCanaryUser,
	// regardless of mutations to the main policy's writer check.
	waitForBackendPolicyViaCanary(t, canary, run)

	// Test cases: CREATE in run namespace and in non-run namespace
	for _, ns := range []string{run, plain} {
		nsType := "run"
		if ns == plain {
			nsType = "non-run"
		}

		// A non-listed identity is refused
		// MUTATION (a): writer=true → this assertion FAILS (not a timeout)
		if err := asIntruder.Create(ctx, agentgatewayBackend(ns, "intruder-"+nsType)); !refusedWith(err, policy, notABackendWriter) {
			t.Errorf("intruder created a Backend in %s namespace: %v", nsType, err)
		}

		// The operator is allowed
		if err := asOperator.Create(ctx, agentgatewayBackend(ns, "operator-"+nsType)); err != nil {
			t.Errorf("the operator was refused in %s namespace: %v", nsType, err)
		}

		// system:masters (default backendWriters.groups) is allowed
		// MUTATION (b): writer=false → this assertion FAILS
		if err := asAdmin.Create(ctx, agentgatewayBackend(ns, "admin-"+nsType)); err != nil {
			t.Errorf("system:masters was refused in %s namespace: %v", nsType, err)
		}
	}

	// GC finalizer removal is allowed for a non-listed identity
	// MUTATION: Drop touched check → this assertion FAILS
	owned := agentgatewayBackend(run, "gc-test")
	if err := asOperator.Create(ctx, owned); err != nil {
		t.Fatalf("create Backend for GC test: %v", err)
	}
	// Add a finalizer so foreground delete holds it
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
		t.Fatalf("foreground-delete the Backend: %v", err)
	}
	// Re-read and have GC remove the finalizer
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(owned), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers(nil)
	if err := asGC.Update(ctx, &got); err != nil {
		t.Fatalf("the garbage collector could not finish a foreground delete of a Backend: %v", err)
	}
}

// TestBackendWritersUsersAndGroupsAreConsulted tests that both users and groups
// in backendWriters are checked.
func TestBackendWritersUsersAndGroupsAreConsulted(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	ns := scopedNamespace(t, nsName(t, "-ns"), scope, false)
	// Set custom users and groups - include system:masters to keep the default working
	policy := installBackendReservation(t, scope,
		"--set", "admission.backendWriters.users={"+backendAuthor+"}",
		"--set", "admission.backendWriters.groups={"+backendGroup+",system:masters}")
	canary := installBackendCanaryPolicy(t, scope)
	// Grant RBAC to all identities we test (including the group member by username)
	grantBackendWriters(t, scope, []string{ns},
		renderedOperator, backendAuthor, backendGroupMember, intruder, backendCanaryUser)

	asAuthor := as(t, backendAuthor)
	asMember := as(t, backendGroupMember, backendGroup)
	asIntruder := as(t, intruder)

	// INDEPENDENT readiness probe via canary
	waitForBackendPolicyViaCanary(t, canary, ns)

	// A listed user is allowed
	if err := asAuthor.Create(ctx, agentgatewayBackend(ns, "author")); err != nil {
		t.Errorf("a backendWriters user was refused: %v", err)
	}

	// A member of a listed group is allowed
	if err := asMember.Create(ctx, agentgatewayBackend(ns, "member")); err != nil {
		t.Errorf("a backendWriters group member was refused: %v", err)
	}

	// A non-listed identity is refused
	if err := asIntruder.Create(ctx, agentgatewayBackend(ns, "intruder")); !refusedWith(err, policy, notABackendWriter) {
		t.Errorf("a non-writer created a Backend: %v", err)
	}
}

// TestBackendUpdateIsReserved tests that substantive updates are reserved.
func TestBackendUpdateIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	ns := scopedNamespace(t, nsName(t, "-ns"), scope, false)
	policy := installBackendReservation(t, scope,
		"--set", "admission.backendWriters.users={"+backendAuthor+"}")
	canary := installBackendCanaryPolicy(t, scope)
	grantBackendWriters(t, scope, []string{ns},
		renderedOperator, backendAuthor, intruder, gcUser, backendCanaryUser)

	asAuthor := as(t, backendAuthor)
	asIntruder := as(t, intruder)

	// INDEPENDENT readiness probe via canary
	waitForBackendPolicyViaCanary(t, canary, ns)

	// Create a Backend
	backend := agentgatewayBackend(ns, "update-test")
	if err := asAuthor.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}

	// Table-driven substantive update tests
	for _, tc := range []struct {
		name   string
		mutate func(*unstructured.Unstructured)
	}{
		{"spec", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Stateful", "spec", "mcp", "sessionRouting")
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
			got.SetGroupVersionKind(backend.GroupVersionKind())
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(backend), &got); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&got)
			if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notABackendWriter) {
				t.Errorf("a non-writer updated a Backend's %s: %v", tc.name, err)
			}
		})
	}

	// A listed user CAN update
	var got unstructured.Unstructured
	got.SetGroupVersionKind(backend.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(backend), &got); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(got.Object, "Stateful", "spec", "mcp", "sessionRouting")
	if err := asAuthor.Update(ctx, &got); err != nil {
		t.Errorf("a backendWriters user was refused from updating a Backend: %v", err)
	}
}
