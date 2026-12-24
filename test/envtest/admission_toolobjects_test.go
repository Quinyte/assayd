// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 07 A9: tool-object reservations for managed routes and policies in the
// Gateway namespace. Measured against a real API server, with the chart's own
// rendered `assayd-tool-objects`, for each identity the rule names.
//
// The rendered policy applies only to the Gateway namespace (selected by
// kubernetes.io/metadata.name). The test creates a Gateway namespace for each
// test run. Its CEL, resource rules and operations are applied exactly as
// rendered. The chart test pins that it scopes to the Gateway namespace
// (test/chart, TestADefaultInstallRunsOneOperatorAndNothingElse).

const (
	// Fragment of the validation's message
	notOperatorToolObjects = "managed tool routes and policies are authored by the assayd operator only"
)

// installToolObjectsReservation applies the chart's assayd-tool-objects, rendered
// with helmArgs, under a name of this test's, narrowed to namespaces carrying scope.
// A sentinel validation is PREPENDED as the FIRST validation; use waitForToolObjectsSentinel
// to confirm the policy is live before assertions.
func installToolObjectsReservation(t *testing.T, scope, gwNS string, helmArgs ...string) string {
	t.Helper()
	ctx := context.Background()
	const name = "assayd-tool-objects"
	// Render with the gateway namespace matching the test's gateway namespace
	args := append([]string{"--set", "gateway.namespace=" + gwNS}, helmArgs...)
	docs := renderedAdmission(t, args...)
	pol, bind := docs["ValidatingAdmissionPolicy/"+name], docs["ValidatingAdmissionPolicyBinding/"+name]
	if pol == nil || bind == nil {
		t.Fatalf("the chart renders no policy and binding named %s", name)
	}
	pol, bind = pol.DeepCopy(), bind.DeepCopy()

	// The rendered policy uses namespaceSelector with kubernetes.io/metadata.name
	// matching the gateway namespace. We also add the scope label for test isolation.
	sel, _, _ := unstructured.NestedMap(pol.Object, "spec", "matchConstraints", "namespaceSelector")
	if sel == nil {
		t.Fatalf("the rendered %s has no namespaceSelector", name)
	}
	// Add the scope label as a matchExpression
	matchExpressions, _, _ := unstructured.NestedSlice(pol.Object, "spec", "matchConstraints", "namespaceSelector", "matchExpressions")
	matchExpressions = append(matchExpressions, map[string]any{
		"key":      scopeLabel,
		"operator": "In",
		"values":   []any{scope},
	})
	if err := unstructured.SetNestedSlice(pol.Object, matchExpressions, "spec", "matchConstraints", "namespaceSelector", "matchExpressions"); err != nil {
		t.Fatal(err)
	}

	unique := scope + "-tool-objects"
	pol.SetName(unique)
	bind.SetName(unique)
	if err := unstructured.SetNestedField(bind.Object, unique, "spec", "policyName"); err != nil {
		t.Fatal(err)
	}

	// PREPEND sentinel validation as the FIRST validation
	if err := prependSentinel(pol, unique); err != nil {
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

// waitForToolObjectsSentinel waits until the policy's sentinel validation refuses a request
// with its EXACT message ("sentinel: <policy> is live"). It probes with an HTTPRoute.
func waitForToolObjectsSentinel(t *testing.T, policy, ns string) {
	t.Helper()
	ctx := context.Background()
	asSentinel := as(t, sentinelUser)
	sentinelMsg := sentinelMessagePrefix + policy + " is live"
	deadline := time.Now().Add(30 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		r := toolRoute(ns, "sentinel-probe", []string{"mcp.test.tools.assayd.internal"})
		err := asSentinel.Create(ctx, r)
		// Require the sentinel's EXACT message
		if err != nil && strings.Contains(err.Error(), sentinelMsg) {
			return
		}
		if err == nil {
			_ = k8s.Delete(ctx, r)
		}
		last = err
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("sentinel never observed for policy %s (last result: %v)", policy, last)
}

// grantToolObjectWriters gives each user every verb on HTTPRoutes, GRPCRoutes and
// AgentgatewayPolicies in each namespace.
func grantToolObjectWriters(t *testing.T, scope string, namespaces []string, users ...string) {
	t.Helper()
	ctx := context.Background()
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: scope + "-tool-object-writer"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"httproutes", "grpcroutes"}, Verbs: []string{"*"}},
			{APIGroups: []string{"agentgateway.dev"}, Resources: []string{"agentgatewaypolicies"}, Verbs: []string{"*"}},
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
		rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "tool-object-writers", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
			Subjects: subjects}
		if err := k8s.Create(ctx, rb); err != nil {
			t.Fatalf("bind tool object writers in %s: %v", ns, err)
		}
	}
}

// toolRoute creates an HTTPRoute with the given hostnames in the gateway namespace.
func toolRoute(ns, name string, hosts []string) *unstructured.Unstructured {
	hs := make([]any, len(hosts))
	for i, h := range hosts {
		hs[i] = h
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": "assayd", "sectionName": "tools"}},
			"hostnames":  hs,
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": "backend", "port": int64(8080)}},
			}},
		},
	}}
}

// managedToolRoute creates an HTTPRoute with a managed name shape.
func managedToolRoute(ns, agentPrefix, hash string, hosts []string) *unstructured.Unstructured {
	name := agentPrefix + "-" + hash + "-tools"
	r := toolRoute(ns, name, hosts)
	return r
}

// toolGRPCRoute creates a GRPCRoute with the given hostnames in the gateway namespace.
// Uses a tools parentRef section.
func toolGRPCRoute(ns, name string, hosts []string) *unstructured.Unstructured {
	hs := make([]any, len(hosts))
	for i, h := range hosts {
		hs[i] = h
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "GRPCRoute",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": "assayd", "sectionName": "tools"}},
			"hostnames":  hs,
			"rules": []any{map[string]any{
				"backendRefs": []any{map[string]any{"name": "backend", "port": int64(8080)}},
			}},
		},
	}}
}

// toolPolicy creates an AgentgatewayPolicy in the gateway namespace.
// It includes a minimal traffic spec since agentgateway requires at least one of traffic, frontend, or backend.
func toolPolicy(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{
			"targetRefs": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"name":  "some-route",
			}},
			// Minimal traffic spec required by agentgateway CRD - use authorization which has simpler validation
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
}

// managedToolPolicy creates an AgentgatewayPolicy with a managed name shape.
func managedToolPolicy(ns, agentPrefix, hash string) *unstructured.Unstructured {
	name := agentPrefix + "-" + hash + "-tools"
	return toolPolicy(ns, name)
}

// TestToolObjectsManagedNameIsReserved tests that managed name shapes are reserved
// to operators. Covers cases (b) for HTTPRoute and AgentgatewayPolicy.
//
// Mutation coverage:
// - Drop managed name check → intruder CREATE assertions FAIL
// - Disable sentinel → readiness wait FAILS
func TestToolObjectsManagedNameIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	// Gateway namespace - policy applies
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)
	// Non-gateway namespace - policy does not apply
	other := scopedNamespace(t, nsName(t, "-other"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw, other},
		renderedOperator, intruder, gcUser, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)

	// Wait for the policy's sentinel to refuse with EXACT message.
	// MUTATION: disable sentinel → this FAILS with "sentinel never observed"
	waitForToolObjectsSentinel(t, policy, gw)

	// A managed name shape: <prefix 1-46>-<hash 10 hex>-tools
	hash := "0123456789"

	// (b) HTTPRoute with managed name is refused for non-operators
	// MUTATION: drop managed name check → this passes
	r := managedToolRoute(gw, "myagent", hash, []string{"mcp.test"})
	if err := asIntruder.Create(ctx, r); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an HTTPRoute with managed name: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, r); err != nil {
		t.Errorf("the operator was refused from creating an HTTPRoute with managed name: %v", err)
	}

	// (b) AgentgatewayPolicy with managed name is refused for non-operators
	p := managedToolPolicy(gw, "myagent", hash)
	if err := asIntruder.Create(ctx, p); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an AgentgatewayPolicy with managed name: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, p); err != nil {
		t.Errorf("the operator was refused from creating an AgentgatewayPolicy with managed name: %v", err)
	}

	// CONTROL: Outside the gateway namespace, managed names are allowed
	rOther := managedToolRoute(other, "myagent", hash, []string{"mcp.test"})
	if err := asIntruder.Create(ctx, rOther); err != nil {
		t.Errorf("the reservation reached a namespace that is not the gateway namespace: %v", err)
	}
}

// TestToolObjectsToolsHostnameIsReserved tests that hostnames ending in
// .tools.<suffix> are reserved to operators. Covers case (a).
//
// Mutation coverage:
// - Drop tools hostname check → intruder CREATE with tools hostname passes
func TestToolObjectsToolsHostnameIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)

	waitForToolObjectsSentinel(t, policy, gw)

	// (a) HTTPRoute with .tools.<suffix> hostname is refused
	// MUTATION: drop tools hostname check → this passes
	r := toolRoute(gw, "tools-host-route", []string{"myagent.ns.tools.assayd.internal"})
	if err := asIntruder.Create(ctx, r); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an HTTPRoute with tools hostname: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, r); err != nil {
		t.Errorf("the operator was refused from creating an HTTPRoute with tools hostname: %v", err)
	}

	// A route without tools hostname is allowed for non-operators
	rNormal := toolRoute(gw, "normal-route", []string{"mcp.example.com"})
	if err := asIntruder.Create(ctx, rNormal); err != nil {
		t.Errorf("intruder was refused from creating a normal HTTPRoute: %v", err)
	}
}

// TestToolObjectsUidLabelIsReserved tests that the assayd.dev/agent-uid label
// is reserved to operators. Covers case (c).
//
// Mutation coverage:
// - Drop uid label check → intruder CREATE with uid label passes
// - Drop uid label change check → intruder UPDATE changing uid passes
func TestToolObjectsUidLabelIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, gcUser, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)
	asGC := as(t, gcUser)

	waitForToolObjectsSentinel(t, policy, gw)

	// (c) HTTPRoute with agent-uid label is refused for non-operators
	// MUTATION: drop uid label check → this passes
	r := toolRoute(gw, "uid-route", []string{"mcp.example.com"})
	r.SetLabels(map[string]string{"assayd.dev/agent-uid": "test-uid-1234"})
	if err := asIntruder.Create(ctx, r); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an HTTPRoute with agent-uid label: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, r); err != nil {
		t.Errorf("the operator was refused from creating an HTTPRoute with agent-uid label: %v", err)
	}

	// (c) Changing the agent-uid label is refused for non-operators
	var got unstructured.Unstructured
	got.SetGroupVersionKind(r.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetLabels(map[string]string{"assayd.dev/agent-uid": "changed-uid"})
	// MUTATION: drop uid label change check → this passes
	if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder changed the agent-uid label: %v", err)
	}

	// (c) Removing the agent-uid label is refused for non-operators
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetLabels(nil)
	if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder removed the agent-uid label: %v", err)
	}

	// The operator can change the uid label
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetLabels(map[string]string{"assayd.dev/agent-uid": "operator-change"})
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Errorf("the operator was refused from changing the agent-uid label: %v", err)
	}

	// (c) Adding an EMPTY agent-uid label is also refused (key presence matters)
	// MUTATION: drop uid label presence check → this passes
	rEmpty := toolRoute(gw, "empty-uid-route", []string{"mcp2.example.com"})
	rEmpty.SetLabels(map[string]string{"assayd.dev/agent-uid": ""})
	if err := asIntruder.Create(ctx, rEmpty); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an HTTPRoute with empty agent-uid label: %v", err)
	}

	// The operator is allowed to create with empty label
	if err := asOperator.Create(ctx, rEmpty); err != nil {
		t.Errorf("the operator was refused from creating an HTTPRoute with empty agent-uid label: %v", err)
	}

	// (c) Removing an EMPTY agent-uid label is refused (key presence matters)
	// MUTATION: drop uid label presence check → this passes
	var gotEmpty unstructured.Unstructured
	gotEmpty.SetGroupVersionKind(rEmpty.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(rEmpty), &gotEmpty); err != nil {
		t.Fatal(err)
	}
	gotEmpty.SetLabels(nil)
	if err := asIntruder.Update(ctx, &gotEmpty); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder removed an empty agent-uid label: %v", err)
	}

	// GC finalizer removal is allowed
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers([]string{"foregroundDeletion"})
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Fatalf("add finalizer: %v", err)
	}
	// By the operator: since design 07 A11 nobody else may delete it.
	if err := asOperator.Delete(ctx, &got, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Fatalf("foreground-delete the route: %v", err)
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers(nil)
	if err := asGC.Update(ctx, &got); err != nil {
		t.Errorf("the garbage collector could not finish a foreground delete: %v", err)
	}
}

// TestToolObjectsGRPCRouteKindGating tests that GRPCRoute is covered by the
// hostname check only, not by the managed name or UID label checks per A9.
//
// Mutation coverage:
// - Add GRPCRoute to UID-label kind gate → the label-allowed case FAILS
func TestToolObjectsGRPCRouteKindGating(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)

	waitForToolObjectsSentinel(t, policy, gw)

	// A GRPCRoute with a managed-shape NAME is ALLOWED (not gated to GRPCRoute)
	hash := "abcdef0123"
	managedName := "myagent-" + hash + "-tools"
	gr := toolGRPCRoute(gw, managedName, []string{"mcp.example.com"})
	if err := asIntruder.Create(ctx, gr); err != nil {
		t.Errorf("GRPCRoute with managed name was refused (should be allowed): %v", err)
	}

	// A GRPCRoute with an assayd.dev/agent-uid label is ALLOWED (not gated to GRPCRoute)
	// MUTATION: add GRPCRoute to UID-label kind gate → this FAILS
	grLabel := toolGRPCRoute(gw, "grpc-with-uid", []string{"mcp2.example.com"})
	grLabel.SetLabels(map[string]string{"assayd.dev/agent-uid": "test-uid-1234"})
	if err := asIntruder.Create(ctx, grLabel); err != nil {
		t.Errorf("GRPCRoute with agent-uid label was refused (should be allowed): %v", err)
	}

	// A GRPCRoute with a *.tools.<suffix> hostname is DENIED
	grTools := toolGRPCRoute(gw, "grpc-tools-host", []string{"myagent.ns.tools.assayd.internal"})
	if err := asIntruder.Create(ctx, grTools); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("GRPCRoute with tools hostname was allowed (should be refused): %v", err)
	}
}

// TestToolObjectsTargetRefsManagedRouteIsReserved tests that AgentgatewayPolicy
// targetRefs naming a managed-shape HTTPRoute are reserved. Covers case (d).
//
// Mutation coverage:
// - Drop targetRefs managed name check → intruder CREATE with targetRefs passes
func TestToolObjectsTargetRefsManagedRouteIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)

	waitForToolObjectsSentinel(t, policy, gw)

	hash := "abcdef0123"
	managedRouteName := "myagent-" + hash + "-tools"

	// (d) AgentgatewayPolicy with targetRefs naming a managed-shape route is refused
	// MUTATION: drop targetRefs managed name check → this passes
	p := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "targets-managed", "namespace": gw},
		"spec": map[string]any{
			"targetRefs": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"name":  managedRouteName,
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, p); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an AgentgatewayPolicy targeting a managed route: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, p); err != nil {
		t.Errorf("the operator was refused from creating an AgentgatewayPolicy targeting a managed route: %v", err)
	}

	// A policy targeting a non-managed route is allowed
	pNormal := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "targets-normal", "namespace": gw},
		"spec": map[string]any{
			"targetRefs": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"name":  "normal-route",
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, pNormal); err != nil {
		t.Errorf("intruder was refused from creating a policy targeting a normal route: %v", err)
	}

	// (d) Retargeting a policy AWAY from a managed route is refused
	// (the OLD object had targetRefs pointing at a managed route)
	// MUTATION: drop targetedManagedRoute check → this passes
	var gotPolicy unstructured.Unstructured
	gotPolicy.SetGroupVersionKind(p.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), &gotPolicy); err != nil {
		t.Fatal(err)
	}
	// Change targetRefs from managed route to normal route
	_ = unstructured.SetNestedSlice(gotPolicy.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io",
		"kind":  "HTTPRoute",
		"name":  "normal-route",
	}}, "spec", "targetRefs")
	if err := asIntruder.Update(ctx, &gotPolicy); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder retargeted a policy away from a managed route: %v", err)
	}

	// The operator can retarget
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), &gotPolicy); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(gotPolicy.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io",
		"kind":  "HTTPRoute",
		"name":  "normal-route-operator",
	}}, "spec", "targetRefs")
	if err := asOperator.Update(ctx, &gotPolicy); err != nil {
		t.Errorf("the operator was refused from retargeting a policy: %v", err)
	}
}

// TestToolObjectsTargetSelectorsIsReserved tests that AgentgatewayPolicy
// targetSelectors that could select managed routes are reserved. Covers case (e).
//
// Mutation coverage:
// - Drop targetSelectors check → intruder CREATE with empty selector passes
// - Drop managed-keys-only selector check → intruder CREATE with managed-keys passes
func TestToolObjectsTargetSelectorsIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)

	waitForToolObjectsSentinel(t, policy, gw)

	// (e) AgentgatewayPolicy with empty targetSelector is refused
	// MUTATION: drop targetSelectors check → this passes
	// Note: empty matchLabels is NOT actually valid per agentgateway CRD - it requires matchLabels.
	// So we test with an empty-valued matchLabels instead.
	pEmpty := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "empty-selector", "namespace": gw},
		"spec": map[string]any{
			"targetSelectors": []any{map[string]any{
				"group":       "gateway.networking.k8s.io",
				"kind":        "HTTPRoute",
				"matchLabels": map[string]any{},
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, pEmpty); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an AgentgatewayPolicy with empty selector: %v", err)
	}

	// The operator is allowed
	if err := asOperator.Create(ctx, pEmpty); err != nil {
		t.Errorf("the operator was refused from creating an AgentgatewayPolicy with empty selector: %v", err)
	}

	// (e) AgentgatewayPolicy with matchLabels containing only managed-route keys is refused
	// MUTATION: drop managed-keys-only selector check → this passes
	pManagedKeys := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "managed-keys-selector", "namespace": gw},
		"spec": map[string]any{
			"targetSelectors": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"matchLabels": map[string]any{
					"assayd.dev/agent-uid": "some-uid",
				},
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, pManagedKeys); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder created an AgentgatewayPolicy with managed-keys-only selector: %v", err)
	}

	// A policy with a non-managed key in matchLabels is allowed
	pOtherKey := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "other-keys-selector", "namespace": gw},
		"spec": map[string]any{
			"targetSelectors": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"matchLabels": map[string]any{
					"my-org/custom-label": "value",
				},
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, pOtherKey); err != nil {
		t.Errorf("intruder was refused from creating a policy with non-managed selector: %v", err)
	}

	// (e) Retargeting a policy AWAY from a managed-keys selector is refused
	// (the OLD object had targetSelectors with managed-only keys)
	// MUTATION: drop selectorMatchedManaged check → this passes
	var gotManaged unstructured.Unstructured
	gotManaged.SetGroupVersionKind(pManagedKeys.GroupVersionKind())
	// The operator creates the policy with managed-keys selector first
	if err := asOperator.Create(ctx, pManagedKeys); err != nil {
		t.Fatalf("operator create policy with managed selector: %v", err)
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(pManagedKeys), &gotManaged); err != nil {
		t.Fatal(err)
	}
	// Change targetSelectors from managed-keys to non-managed-keys
	_ = unstructured.SetNestedSlice(gotManaged.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io",
		"kind":  "HTTPRoute",
		"matchLabels": map[string]any{
			"my-org/custom-label": "new-value",
		},
	}}, "spec", "targetSelectors")
	if err := asIntruder.Update(ctx, &gotManaged); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder retargeted a policy away from a managed selector: %v", err)
	}

	// The operator can retarget
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(pManagedKeys), &gotManaged); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(gotManaged.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io",
		"kind":  "HTTPRoute",
		"matchLabels": map[string]any{
			"my-org/operator-label": "value",
		},
	}}, "spec", "targetSelectors")
	if err := asOperator.Update(ctx, &gotManaged); err != nil {
		t.Errorf("the operator was refused from retargeting a policy selector: %v", err)
	}
}

// TestToolObjectsOldObjectIsChecked tests that pre-existing managed objects
// cannot be edited by non-operators. This covers old-object cases.
//
// Mutation coverage:
// - Drop old-object check → intruder UPDATE removing tools hostname passes
func TestToolObjectsOldObjectIsChecked(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)
	asOperator := as(t, renderedOperator)

	waitForToolObjectsSentinel(t, policy, gw)

	// Create a route with tools hostname as operator
	r := toolRoute(gw, "old-tools-route", []string{"myagent.ns.tools.assayd.internal"})
	if err := asOperator.Create(ctx, r); err != nil {
		t.Fatalf("create tools route: %v", err)
	}

	// A non-operator cannot edit it to remove the tools hostname
	// (the old object has the tools hostname, so the write involves a managed object)
	// MUTATION: drop old-object check → this passes
	var got unstructured.Unstructured
	got.SetGroupVersionKind(r.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedStringSlice(got.Object, []string{"normal.example.com"}, "spec", "hostnames")
	if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notOperatorToolObjects) {
		t.Errorf("intruder edited a pre-existing tools route: %v", err)
	}

	// The operator can edit it
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedStringSlice(got.Object, []string{"operator-edit.example.com"}, "spec", "hostnames")
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Errorf("the operator was refused from editing a tools route: %v", err)
	}
}

// TestToolObjectsUnrelatedObjectsAllowed tests that non-managed objects are
// allowed for non-operators in the gateway namespace.
func TestToolObjectsUnrelatedObjectsAllowed(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, sentinelUser)

	asIntruder := as(t, intruder)

	waitForToolObjectsSentinel(t, policy, gw)

	// A normal route (no managed name, no tools hostname, no uid label) is allowed
	r := toolRoute(gw, "normal-unrelated", []string{"normal.example.com"})
	if err := asIntruder.Create(ctx, r); err != nil {
		t.Errorf("intruder was refused from creating an unrelated HTTPRoute: %v", err)
	}

	// A normal policy (no managed name, no managed targetRefs, no problematic selector) is allowed
	p := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1",
		"kind":       "AgentgatewayPolicy",
		"metadata":   map[string]any{"name": "normal-unrelated-policy", "namespace": gw},
		"spec": map[string]any{
			"targetRefs": []any{map[string]any{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
				"name":  "normal-unrelated",
			}},
			"traffic": map[string]any{
				"authorization": map[string]any{
					"action": "Allow",
					"policy": map[string]any{"matchExpressions": []any{"true"}},
				},
			},
		},
	}}
	if err := asIntruder.Create(ctx, p); err != nil {
		t.Errorf("intruder was refused from creating an unrelated AgentgatewayPolicy: %v", err)
	}
}

// TestToolObjectsGCFinalizerRemovalAllowed tests that the garbage collector
// can finish foreground deletes of managed objects.
//
// Mutation coverage:
// - Drop touched check → GC finalizer removal refused
func TestToolObjectsGCFinalizerRemovalAllowed(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, gcUser, sentinelUser)

	asOperator := as(t, renderedOperator)
	asGC := as(t, gcUser)

	waitForToolObjectsSentinel(t, policy, gw)

	// Create a managed route with finalizer
	hash := "0123456789"
	r := managedToolRoute(gw, "gc-test-agent", hash, []string{"mcp.test"})
	r.SetLabels(map[string]string{"assayd.dev/agent-uid": "test-uid"})
	if err := asOperator.Create(ctx, r); err != nil {
		t.Fatalf("create managed route: %v", err)
	}

	// Add a finalizer
	var got unstructured.Unstructured
	got.SetGroupVersionKind(r.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers([]string{"foregroundDeletion"})
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Fatalf("add finalizer: %v", err)
	}

	// Foreground delete
	// By the operator: since design 07 A11 nobody else may delete it.
	if err := asOperator.Delete(ctx, &got, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
		t.Fatalf("foreground-delete the route: %v", err)
	}

	// Re-read and have GC remove the finalizer
	// MUTATION: Drop touched check → this FAILS
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	got.SetFinalizers(nil)
	if err := asGC.Update(ctx, &got); err != nil {
		t.Errorf("the garbage collector could not finish a foreground delete: %v", err)
	}
}

// TestToolObjectsUpdateIsReserved tests that substantive updates to managed
// objects are reserved to operators.
//
// Mutation coverage:
// - Allow spec update → intruder UPDATE spec passes
// - Allow label update → intruder UPDATE labels passes
// - Allow annotation update → intruder UPDATE annotations passes
// - Allow finalizer addition → intruder UPDATE adding finalizer passes
// - Allow ownerRef addition → intruder UPDATE adding owner passes
func TestToolObjectsUpdateIsReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)

	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw},
		renderedOperator, intruder, gcUser, sentinelUser)

	asOperator := as(t, renderedOperator)
	asIntruder := as(t, intruder)

	waitForToolObjectsSentinel(t, policy, gw)

	// Create a managed route
	hash := "fedcba9876"
	r := managedToolRoute(gw, "update-test", hash, []string{"mcp.test"})
	r.SetLabels(map[string]string{"assayd.dev/agent-uid": "test-uid"})
	if err := asOperator.Create(ctx, r); err != nil {
		t.Fatalf("create managed route: %v", err)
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
			labels := u.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["new"] = "label"
			u.SetLabels(labels)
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
			got.SetGroupVersionKind(r.GroupVersionKind())
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&got)
			if err := asIntruder.Update(ctx, &got); !refusedWith(err, policy, notOperatorToolObjects) {
				t.Errorf("a non-operator updated a managed route's %s: %v", tc.name, err)
			}
		})
	}

	// The operator CAN update
	var got unstructured.Unstructured
	got.SetGroupVersionKind(r.GroupVersionKind())
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedStringSlice(got.Object, []string{"operator.example.test"}, "spec", "hostnames")
	if err := asOperator.Update(ctx, &got); err != nil {
		t.Errorf("the operator was refused from updating a managed route: %v", err)
	}
}
