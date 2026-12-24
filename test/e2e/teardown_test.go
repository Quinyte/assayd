// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
)

var agentgatewayPolicyGVK = schema.GroupVersionKind{
	Group: "agentgateway.dev", Version: "v1alpha1", Kind: "AgentgatewayPolicy",
}

// Design 07 A11 (#177) reserves DELETE of an Agent's serving route and its
// -auth policy to the operator. Deleting the Agent must still complete its
// finalizer, and that finalizer deletes both before it lets go (A6.10), so a
// finalizer that completes is the evidence that the operator's deletes were
// admitted. Only a real cluster shows this: here the deletes run as the
// operator's ServiceAccount against the chart's installed policies, while
// envtest's reconciler runs as an administrator and installs no policy beside
// it. The gone-checks after it are weaker: if this was the last Agent in
// assayd-e2e, the run namespace terminates and the namespace controller may
// remove the two under the terminating-namespace exception instead.
// TestDeletingTheLastAgentRemovesItsRunNamespace covers that path.
func TestDeletingAnAgentRemovesItsReservedObjects(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	requireGateway(t)
	ctx := context.Background()
	ensureNamespace(t, ctx, "assayd-e2e")

	const name = "teardown"
	ensureAPIKeys(t, ctx)
	deployResponder(t, ctx, name, img)
	waitForPublishedRoute(t, ctx, name, 3*time.Minute)
	routeKey := emittedRouteKey(t, name)
	policyName, err := compiler.AuthPolicyName(name)
	if err != nil {
		t.Fatal(err)
	}
	policyKey := types.NamespacedName{Namespace: runNS, Name: policyName}
	newRoute := func() client.Object {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(httpRouteGVK)
		return u
	}
	newPolicy := func() client.Object {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(agentgatewayPolicyGVK)
		return u
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := k8s.Get(ctx, policyKey, newPolicy())
		if err == nil {
			break
		}
		if !apierrors.IsNotFound(err) || time.Now().After(deadline) {
			t.Fatalf("the operator's -auth policy %s never appeared beside the published route: %v",
				policyKey, err)
		}
		time.Sleep(2 * time.Second)
	}

	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"}}
	if err := k8s.Delete(ctx, agent); err != nil {
		t.Fatalf("delete the Agent: %v", err)
	}
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(agent), 2*time.Minute,
		func() client.Object { return &assaydv1alpha1.Agent{} }); !r.gone {
		t.Fatalf("the Agent was not deleted in 2m, finalizers=%v, last error %v: the operator's "+
			"teardown may be refused by a reservation that now covers DELETE", r.finalizers, r.lastErr)
	}
	for what, c := range map[string]struct {
		key types.NamespacedName
		obj func() client.Object
	}{
		"serving route": {routeKey, newRoute},
		"-auth policy":  {policyKey, newPolicy},
	} {
		if r := waitGone(t, ctx, c.key, time.Minute, c.obj); !r.gone {
			t.Errorf("the Agent's %s %s outlived it, last error %v: the operator's delete of it "+
				"must be admitted by design 07 A11", what, c.key, r.lastErr)
		}
	}
}

// Design 07 A11 admits any DELETE in a namespace that is being deleted, so
// that deleting a run namespace still empties it. The rule names no identity:
// which identity the namespace controller deletes as depends on how
// kube-controller-manager runs. Envtest has no namespace controller, so only a
// real cluster shows the exception doing its job. Here the last Agent of its
// own namespace is deleted with a key set still in its run namespace. The
// finalizer revokes the serving route and the -auth policy itself before it
// deletes the run namespace, so the key set, which nothing but its writers may
// delete, is what the namespace controller must remove under the exception
// before the run namespace can go.
//
// The same run namespace first proves A11's other exception against the real
// garbage collector, whose username the rule does name: a key set owned by
// another ConfigMap must go when its owner is deleted.
func TestDeletingTheLastAgentRemovesItsRunNamespace(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	requireGateway(t)
	ctx := context.Background()

	const srcNS, name = "assayd-e2e-teardown", "lastagent"
	ensureNamespace(t, ctx, srcNS)
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: srcNS}})
	})
	runNamespace := controller.RunNamespaceName(srcNS)

	agent := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: srcNS},
		Spec: assaydv1alpha1.AgentSpec{Runtime: &assaydv1alpha1.AgentRuntime{
			Image: img,
			Env:   []corev1.EnvVar{{Name: "AGENT_NAME", Value: name}},
		}},
	}
	_ = k8s.Delete(ctx, agent)
	if err := k8s.Create(ctx, agent); err != nil {
		t.Fatalf("create the Agent: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), agent) })

	routeName, err := compiler.ServingRouteName(name)
	if err != nil {
		t.Fatal(err)
	}
	policyName, err := compiler.AuthPolicyName(name)
	if err != nil {
		t.Fatal(err)
	}
	reserved := map[string]struct {
		key types.NamespacedName
		gvk schema.GroupVersionKind
	}{
		"serving route": {types.NamespacedName{Namespace: runNamespace, Name: routeName}, httpRouteGVK},
		"-auth policy":  {types.NamespacedName{Namespace: runNamespace, Name: policyName}, agentgatewayPolicyGVK},
	}
	deadline := time.Now().Add(4 * time.Minute)
	for what, r := range reserved {
		for {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(r.gvk)
			err := k8s.Get(ctx, r.key, u)
			if err == nil {
				break
			}
			if !apierrors.IsNotFound(err) || time.Now().After(deadline) {
				t.Fatalf("the operator never wrote the Agent's %s %s: %v", what, r.key, err)
			}
			time.Sleep(2 * time.Second)
		}
	}
	sum := sha256.Sum256([]byte(permittedKey))
	keys := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "teardown-api-keys",
			Namespace: runNamespace,
			Labels:    map[string]string{compiler.APIKeySourceLabel: compiler.APIKeySourceValue},
		},
		Data: map[string]string{permittedKey: fmt.Sprintf(`{"keyHash":"sha256:%s","metadata":{"group":%q}}`,
			hex.EncodeToString(sum[:]), admittedGroup)},
	}
	if err := keyAdminClient(t).Create(ctx, keys); err != nil {
		t.Fatalf("write a key set into the run namespace: %v", err)
	}

	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "teardown-owner", Namespace: runNamespace}}
	if err := keyAdminClient(t).Create(ctx, owner); err != nil {
		t.Fatalf("write the owner ConfigMap: %v", err)
	}
	dependent := keys.DeepCopy()
	dependent.ResourceVersion = ""
	dependent.Name = "teardown-owned-keys"
	dependent.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap",
		Name: owner.Name, UID: owner.UID}}
	if err := keyAdminClient(t).Create(ctx, dependent); err != nil {
		t.Fatalf("write a key set owned by %s: %v", owner.Name, err)
	}
	if err := keyAdminClient(t).Delete(ctx, owner); err != nil {
		t.Fatalf("delete the owner ConfigMap: %v", err)
	}
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(dependent), 2*time.Minute,
		func() client.Object { return &corev1.ConfigMap{} }); !r.gone {
		t.Fatalf("the owned key set outlived its owner by 2m, last error %v: design 07 A11 admits the "+
			"garbage collector's DELETE of a dependent, and this cluster's collector may run under a "+
			"username the policy does not name", r.lastErr)
	}

	if err := k8s.Delete(ctx, agent); err != nil {
		t.Fatalf("delete the Agent: %v", err)
	}
	if r := waitGone(t, ctx, client.ObjectKeyFromObject(agent), 3*time.Minute,
		func() client.Object { return &assaydv1alpha1.Agent{} }); !r.gone {
		t.Fatalf("the Agent was not deleted in 3m, finalizers=%v, last error %v", r.finalizers, r.lastErr)
	}
	r := waitGone(t, ctx, types.NamespacedName{Name: runNamespace}, 3*time.Minute,
		func() client.Object { return &corev1.Namespace{} })
	if r.gone {
		return
	}
	var conditions []corev1.NamespaceCondition
	if ns, ok := r.lastObj.(*corev1.Namespace); ok {
		conditions = ns.Status.Conditions
	}
	left := []string{}
	for what, o := range reserved {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(o.gvk)
		if k8s.Get(ctx, o.key, u) == nil {
			left = append(left, what)
		}
	}
	if k8s.Get(ctx, client.ObjectKeyFromObject(keys), &corev1.ConfigMap{}) == nil {
		left = append(left, "key set")
	}
	t.Fatalf("the run namespace %s outlived its last Agent by 3m; still in it: %v; conditions %+v; "+
		"last error %v. Design 07 A11 admits any DELETE in a terminating namespace, so the namespace "+
		"controller's deletes must not be refused", runNamespace, left, conditions, r.lastErr)
}
