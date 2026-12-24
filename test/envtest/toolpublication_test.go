// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

type toolPublicationFence struct {
	effectiveToolAttester
	allow         bool
	calls         int
	beforePublish func()
}

func (f *toolPublicationFence) PublishIfCurrent(_ context.Context, _ string, publish func() error) (bool, error) {
	f.calls++
	if !f.allow {
		return false, nil
	}
	if f.beforePublish != nil {
		f.beforePublish()
	}
	return true, publish()
}

func TestToolForwardingWriteUsesAttestationFence(t *testing.T) {
	const name = "tool-publication-fence"
	const backend = "tool-publication-fence-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	fence := &toolPublicationFence{}
	r.ToolAttestation = fence
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the tool route started forwarding despite the final authority fence refusing the write")
	}
	if fence.calls != 1 {
		t.Fatalf("the forwarding pass did not ask the attester to fence the write: calls=%d", fence.calls)
	}
	fence.allow = true
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatal("the tool route did not start forwarding after the fence allowed it")
	}
}

func TestToolForwardingWriteRechecksRouteGeneration(t *testing.T) {
	const name = "tool-publication-generation"
	const backend = "tool-publication-generation-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	before := toolRouteExists(t, a.Namespace, name)
	fence := &toolPublicationFence{allow: true, beforePublish: func() {
		ctx := context.Background()
		route := toolRouteExists(t, a.Namespace, name)
		route.Spec.Hostnames = []gatewayv1.Hostname{"transition.example.com"}
		if err := k8s.Update(ctx, route); err != nil {
			t.Fatal(err)
		}
		// Restore the exact prepared spec without writing a Gateway report.
		// A spec comparison alone cannot catch this generation change.
		route.Spec.Hostnames = before.Spec.Hostnames
		if err := k8s.Update(ctx, route); err != nil {
			t.Fatal(err)
		}
	}}
	r.ToolAttestation = fence
	reconcileOnce(t, r, a)
	route := toolRouteExists(t, a.Namespace, name)
	if fence.calls != 1 || route.Generation <= before.Generation || !reflect.DeepEqual(route.Spec.Hostnames, before.Spec.Hostnames) {
		t.Fatal("test did not change the route generation after the first convergence check")
	}
	if len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the route started forwarding after its checked generation changed")
	}
}

func TestToolForwardingWriteRequiresRecordedPolicyUID(t *testing.T) {
	const name = "tool-publication-policy-uid"
	const backend = "tool-publication-policy-uid-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	old := toolPolicyExists(t, a.Namespace, name)
	fence := &toolPublicationFence{allow: true, beforePublish: func() {
		ctx := context.Background()
		if err := k8s.Delete(ctx, old); err != nil {
			t.Fatal(err)
		}
		replacement := old.DeepCopy()
		replacement.SetResourceVersion("")
		replacement.SetUID("")
		delete(replacement.Object, "status")
		if err := k8s.Create(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		acceptToolPolicy(t, a.Namespace, name)
	}}
	r.ToolAttestation = fence
	reconcileOnce(t, r, a)
	if fence.calls != 1 || toolPolicyExists(t, a.Namespace, name).GetUID() == old.GetUID() {
		t.Fatal("test did not replace the policy between staging and forwarding")
	}
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("route started forwarding with a policy UID other than the one recorded")
	}
}

func TestToolPolicyWithdrawsWhenNewServingRevisionHasUnapprovedBackend(t *testing.T) {
	const name = "tool-unapproved-serving"
	a, r, oldRoute := publishedToolsAgent(t, name)
	oldPolicy := toolPolicyExists(t, a.Namespace, name)
	oldDigest := liveAgent(t, a).Status.ActiveRevisionDigest
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools[0].BackendRef.Name = "missing-new-serving-backend"
	})
	held := settle(t, r, a)
	if held.Status.ActiveRevisionDigest != oldDigest || held.Status.CandidateRevision == "" {
		t.Fatal("setup did not stage a distinct candidate")
	}
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatal("the unapproved candidate interrupted the old serving tool route")
	}
	markAvailable(t, a.Namespace, controller.WorkloadName(name, held.Status.CandidateRevision), 1)
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ActiveRevisionDigest != held.Status.CandidateRevisionDigest {
		t.Fatal("setup did not promote the available revision")
	}
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); route.Generation <= oldRoute.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the old tool route still forwards after the new committed Backend failed verification")
	}
	if policy := toolPolicyExists(t, a.Namespace, name); policy == nil || !reflect.DeepEqual(policy.Object["spec"], oldPolicy.Object["spec"]) {
		t.Fatal("withdrawing the previous revision mutated its old policy")
	}
}

func TestToolPolicyWaitsForWithdrawalBeforeRepairingDrift(t *testing.T) {
	const name = "tool-repair-after-withdrawal"
	a, r, published := publishedToolsAgent(t, name)
	policy := toolPolicyExists(t, a.Namespace, name)
	originalSpec := policy.DeepCopy().Object["spec"]
	different := controller.RenderToolPolicy(a.Name, a.Namespace, string(a.UID), r.Gateway, []string{"different"}, 0, published.Name)
	policy.Object["spec"] = different.Object["spec"]
	if err := k8s.Update(context.Background(), policy); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); route.Generation <= published.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the route was not withdrawn on policy drift")
	}
	reconcileOnce(t, r, a)
	if got := toolPolicyExists(t, a.Namespace, name); !reflect.DeepEqual(got.Object["spec"], different.Object["spec"]) {
		t.Fatal("the policy was repaired before a current Gateway report confirmed withdrawal")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if got := toolPolicyExists(t, a.Namespace, name); !reflect.DeepEqual(got.Object["spec"], originalSpec) {
		t.Fatal("the policy was not repaired after confirmed withdrawal")
	}
}

func TestToolPolicyWithdrawsForApprovedBackendChanges(t *testing.T) {
	for _, variation := range []string{"spec-edit", "replacement"} {
		t.Run(variation, func(t *testing.T) {
			name := "tool-backend-identity-" + variation
			a, r, published := publishedToolsAgent(t, name)
			previous := liveAgent(t, a).Status.ToolPolicy
			ctx := context.Background()
			b := controller.NewAgentgatewayBackend()
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: r.Gateway.Namespace, Name: previous.BackendName}, b); err != nil {
				t.Fatal(err)
			}
			b.SetAnnotations(map[string]string{"test.assayd.dev/note": "equivalent edit"})
			if err := k8s.Update(ctx, b); err != nil {
				t.Fatal(err)
			}
			reconcileOnce(t, r, a)
			if route := toolRouteExists(t, a.Namespace, name); route.Generation != published.Generation || len(route.Spec.Rules[0].BackendRefs) != 1 {
				t.Fatal("a metadata-only Backend edit restarted publication")
			}
			if variation == "spec-edit" {
				targets, _, err := unstructured.NestedSlice(b.Object, "spec", "mcp", "targets")
				if err != nil || len(targets) != 1 {
					t.Fatalf("setup has no static target: %v", err)
				}
				targets[0].(map[string]any)["static"].(map[string]any)["port"] = int64(8081)
				if err := unstructured.SetNestedSlice(b.Object, targets, "spec", "mcp", "targets"); err != nil {
					t.Fatal(err)
				}
				if err := k8s.Update(ctx, b); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := k8s.Delete(ctx, b); err != nil {
					t.Fatal(err)
				}
				b.SetResourceVersion("")
				b.SetUID("")
				if err := k8s.Create(ctx, b); err != nil {
					t.Fatal(err)
				}
			}
			reconcileOnce(t, r, a)
			if route := toolRouteExists(t, a.Namespace, name); route.Generation <= published.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
				t.Fatal("the tool route still forwards after the approved Backend identity changed")
			}
			if got := liveAgent(t, a).Status.ToolPolicy; got == nil || got.BackendUID != previous.BackendUID || got.BackendSpecChecksum != previous.BackendSpecChecksum {
				t.Fatal("the previous Backend identity was lost before withdrawal was confirmed")
			}
			acceptToolRoute(t, a.Namespace, name)
			reconcileOnce(t, r, a)
			got := liveAgent(t, a).Status.ToolPolicy
			if got == nil || (got.BackendUID == previous.BackendUID && got.BackendSpecChecksum == previous.BackendSpecChecksum) {
				t.Fatal("the new Backend identity was not recorded after confirmed withdrawal")
			}
		})
	}
}

func TestToolPolicyWithdrawsWhenForeignLimiterMatchesPublishedRoute(t *testing.T) {
	const name = "tool-foreign-limiter"
	a, r, published := publishedToolsAgent(t, name)
	ctx := context.Background()
	foreign := controller.RenderToolPolicy(a.Name, a.Namespace, "foreign-owner", r.Gateway, []string{"echo"}, 5, published.Name)
	foreign.SetName("test-foreign-local-limiter")
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyOverridden)
	if route := toolRouteExists(t, a.Namespace, name); route.Generation <= published.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the tool route still forwards beside a conflicting foreign limiter")
	}
	if err := k8s.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("the tool route republished before its withdrawal was confirmed")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatal("the tool route did not republish after the conflict was removed and withdrawal confirmed")
	}
}

type unavailableToolRouteReader struct {
	client.Client
	key client.ObjectKey
	err error
}

func (r unavailableToolRouteReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, isRoute := object.(*gatewayv1.HTTPRoute); isRoute && key == r.key {
		return r.err
	}
	return r.Client.Get(ctx, key, object, opts...)
}

func TestToolTeardownDoesNotMistakeAMissedOrForbiddenReadForAbsence(t *testing.T) {
	for _, variation := range []string{"cache-miss", "forbidden-live-read"} {
		t.Run(variation, func(t *testing.T) {
			name := "tool-teardown-" + variation
			a, r, route := publishedToolsAgent(t, name)
			ctx := context.Background()
			route.SetFinalizers([]string{"test.assayd.dev/hold"})
			if err := k8s.Update(ctx, route); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if rt := toolRouteExists(t, a.Namespace, name); rt != nil {
					rt.SetFinalizers(nil)
					if err := k8s.Update(ctx, rt); err != nil {
						t.Error(err)
					}
				}
			})
			if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
				t.Fatal(err)
			}
			confirmWithdrawal(t, r, a)
			resource := schema.GroupResource{Group: gatewayv1.GroupName, Resource: "httproutes"}
			key := client.ObjectKeyFromObject(route)
			r.Reader = k8s
			if variation == "cache-miss" {
				r.Client = unavailableToolRouteReader{Client: k8s, key: key, err: apierrors.NewNotFound(resource, key.Name)}
				reconcileOnce(t, r, a)
				if got := toolRouteExists(t, a.Namespace, name); got.GetDeletionTimestamp().IsZero() {
					t.Fatal("a stale cache miss prevented starting deletion of the live route")
				}
			} else {
				r.Reader = unavailableToolRouteReader{Client: k8s, key: key, err: apierrors.NewForbidden(resource, key.Name, errors.New("test denies the read"))}
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); !apierrors.IsForbidden(err) {
					t.Fatalf("forbidden route read must retry: %v", err)
				}
			}
			if policy := toolPolicyExists(t, a.Namespace, name); policy == nil || !policy.GetDeletionTimestamp().IsZero() {
				t.Fatal("policy deletion started without verified live route absence")
			}
		})
	}
}

func TestToolPolicyWithdrawsDriftWithUnresolvedCandidateMaterial(t *testing.T) {
	for _, change := range []string{"policy-missing", "policy-spec", "backend-uid", "live-route", "foreign-limiter"} {
		t.Run(change, func(t *testing.T) {
			name := "tool-early-" + change
			a, r, previous := publishedToolsAgent(t, name)
			mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
				a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "missing-candidate-source"},
				}}}
			})
			ctx := context.Background()
			switch change {
			case "live-route":
				route := previous.DeepCopy()
				route.Spec.Rules[0].BackendRefs[0].Name = "different-backend"
				if err := k8s.Update(ctx, route); err != nil {
					t.Fatal(err)
				}
			case "foreign-limiter":
				foreign := controller.RenderToolPolicy(a.Name, a.Namespace, "foreign-owner", r.Gateway, []string{"echo"}, 5, previous.Name)
				foreign.SetName("test-foreign-limiter-unresolved")
				if err := k8s.Create(ctx, foreign); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
			case "policy-missing":
				if err := k8s.Delete(ctx, toolPolicyExists(t, a.Namespace, name)); err != nil {
					t.Fatal(err)
				}
			case "policy-spec":
				policy := toolPolicyExists(t, a.Namespace, name)
				expected := controller.RenderToolPolicy(a.Name, a.Namespace, string(a.UID), r.Gateway, []string{"different"}, 0, previous.Name)
				policy.Object["spec"] = expected.Object["spec"]
				if err := k8s.Update(ctx, policy); err != nil {
					t.Fatal(err)
				}
			case "backend-uid":
				key := client.ObjectKey{Namespace: r.Gateway.Namespace, Name: name + "-backend"}
				b := controller.NewAgentgatewayBackend()
				if err := k8s.Get(ctx, key, b); err != nil {
					t.Fatal(err)
				}
				if err := k8s.Delete(ctx, b); err != nil {
					t.Fatal(err)
				}
				b.SetUID("")
				b.SetResourceVersion("")
				if err := k8s.Create(ctx, b); err != nil {
					t.Fatal(err)
				}
			}
			reconcileOnce(t, r, a)
			c := condition(liveAgent(t, a), assaydv1alpha1.CondEnvSourceUnresolved)
			if c == nil || c.Status != metav1.ConditionTrue {
				t.Fatalf("setup did not enter the unresolved source path: %+v", c)
			}
			if route := toolRouteExists(t, a.Namespace, name); route == nil || route.Generation <= previous.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
				t.Fatal("unresolved candidate material left the changed publication forwarding")
			}
		})
	}
}

func TestToolApprovalTransitionWithdrawsAndDeletesOldObjects(t *testing.T) {
	const name = "tool-approval-transition"
	a, r, previous := publishedToolsAgent(t, name)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].RequiresApproval = true })
	reconcileOnce(t, r, a)
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBindingUnsupported)
	if route := toolRouteExists(t, a.Namespace, name); route == nil || route.Generation <= previous.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("an unsupported tool approval requirement left the old route forwarding")
	}
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if toolRouteExists(t, a.Namespace, name) != nil || toolPolicyExists(t, a.Namespace, name) != nil || liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("confirmed same-namespace withdrawal did not remove the old route and policy before clearing their record")
	}
}

type retiredToolGatewayReader struct {
	client.Reader
	key             client.ObjectKey
	listenerRemoved bool
}

func (r retiredToolGatewayReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if gw, isGateway := object.(*gatewayv1.Gateway); isGateway && key == r.key {
		if !r.listenerRemoved {
			return apierrors.NewNotFound(schema.GroupResource{Group: gatewayv1.GroupName, Resource: "gateways"}, key.Name)
		}
		if err := r.Reader.Get(ctx, key, object, opts...); err != nil {
			return err
		}
		// Keep the Gateway and its serving listener but retire tools.
		listeners := gw.Spec.Listeners[:0]
		for _, l := range gw.Spec.Listeners {
			if string(l.Name) != controller.ToolsListenerName {
				listeners = append(listeners, l)
			}
		}
		gw.Spec.Listeners = listeners
		return nil
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func TestToolWithdrawalUsesLiveAbsenceWhenOldGatewayCannotReport(t *testing.T) {
	t.Run("gateway-removed", func(t *testing.T) { assertToolWithdrawalWithoutGatewayReport(t, false) })
	t.Run("tools-listener-removed", func(t *testing.T) { assertToolWithdrawalWithoutGatewayReport(t, true) })
}

func assertToolWithdrawalWithoutGatewayReport(t *testing.T, listenerRemoved bool) {
	t.Helper()
	name := "tool-retired-gateway"
	if listenerRemoved {
		name = "tool-retired-listener"
	}
	a, r, route := publishedToolsAgent(t, name)
	ctx := context.Background()
	route.SetFinalizers([]string{"test.assayd.dev/hold"})
	if err := k8s.Update(ctx, route); err != nil {
		t.Fatal(err)
	}
	r.Reader = retiredToolGatewayReader{Reader: k8s, key: client.ObjectKey{Namespace: r.Gateway.Namespace, Name: r.Gateway.Name}, listenerRemoved: listenerRemoved}
	r.Gateway.Enabled = false
	reconcileOnce(t, r, a)
	route = toolRouteExists(t, a.Namespace, name)
	if route == nil || route.GetDeletionTimestamp().IsZero() || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("withdrawal did not start route deletion when the retired Gateway could no longer report")
	}
	if policy := toolPolicyExists(t, a.Namespace, name); policy == nil || !policy.GetDeletionTimestamp().IsZero() || liveAgent(t, a).Status.ToolPolicy == nil {
		t.Fatal("withdrawal advanced past a route held by a finalizer")
	}
	route.SetFinalizers(nil)
	if err := k8s.Update(ctx, route); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, a)
	if toolPolicyExists(t, a.Namespace, name) != nil || liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("live route absence did not complete cleanup without a Gateway report")
	}
}

type toolStagingBoundaryReader struct {
	client.Reader
	beforeDecision func()
}

func (r *toolStagingBoundaryReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, object, opts...)
	if _, isGateway := object.(*gatewayv1.Gateway); err == nil && isGateway && r.beforeDecision != nil {
		before := r.beforeDecision
		r.beforeDecision = nil
		before()
	}
	return err
}

func TestToolStagingNeverUpdatesAReplacementOfTheCheckedObject(t *testing.T) {
	for _, kind := range []string{"route", "policy"} {
		t.Run(kind, func(t *testing.T) {
			name := "tool-staging-replacement-" + kind
			backend := name + "-backend"
			mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
			a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
				a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
					Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
				}}
			})
			acceptToolRoute(t, a.Namespace, name)
			ctx := context.Background()
			var old client.Object
			if kind == "route" {
				route := toolRouteExists(t, a.Namespace, name)
				route.Spec.Hostnames = []gatewayv1.Hostname{"prepared-drift.example.com"}
				old = route
			} else {
				policy := toolPolicyExists(t, a.Namespace, name)
				intended := controller.RenderToolPolicy(a.Name, a.Namespace, string(a.UID), r.Gateway, []string{"different"}, 0, policy.GetName())
				policy.Object["spec"] = intended.Object["spec"]
				old = policy
			}
			if err := k8s.Update(ctx, old); err != nil {
				t.Fatal(err)
			}
			replacement := old.DeepCopyObject().(client.Object)
			const otherUID = "another-agent"
			reader := &toolStagingBoundaryReader{Reader: k8s, beforeDecision: func() {
				if err := k8s.Delete(ctx, old); err != nil {
					t.Fatal(err)
				}
				replacement.SetUID("")
				replacement.SetResourceVersion("")
				replacement.SetLabels(map[string]string{controller.LabelAgentUID: otherUID})
				if err := k8s.Create(ctx, replacement); err != nil {
					t.Fatal(err)
				}
			}}
			r.Reader = reader
			_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			if reader.beforeDecision != nil {
				t.Fatal("setup did not replace the object after the staging read")
			}
			got := replacement.DeepCopyObject().(client.Object)
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(replacement), got); err != nil {
				t.Fatal(err)
			}
			if got.GetUID() != replacement.GetUID() || got.GetLabels()[controller.LabelAgentUID] != otherUID || got.GetResourceVersion() != replacement.GetResourceVersion() {
				t.Fatal("staging updated an object other than the live object it originally checked")
			}
		})
	}
}

type forbiddenToolPolicyReader struct {
	client.Reader
	key client.ObjectKey
}

func (r forbiddenToolPolicyReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if u, ok := object.(*unstructured.Unstructured); ok && u.GetKind() == controller.AgentgatewayPolicyGVK.Kind && key == r.key {
		return apierrors.NewForbidden(schema.GroupResource{Group: "agentgateway.dev", Resource: "agentgatewaypolicies"}, key.Name, errors.New("test denies the tool policy read"))
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func TestToolPolicyReadFailureDoesNotPreventA2APromotion(t *testing.T) {
	const name = "tool-failed-read-a2a"
	a, r, _ := publishedToolsAgent(t, name)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) { a.Spec.Tools[0].AllowedTools = []string{"new"} })
	held := settle(t, r, a)
	if held.Status.CandidateRevision == "" || held.Status.CandidateRevision == held.Status.ActiveRevision {
		t.Fatal("setup failed to stage a separate candidate")
	}
	markAvailable(t, a.Namespace, controller.WorkloadName(name, held.Status.CandidateRevision), 1)
	r.Reader = forbiddenToolPolicyReader{Reader: k8s, key: client.ObjectKeyFromObject(toolPolicyExists(t, a.Namespace, name))}
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil {
		t.Fatalf("tool-only read failure aborted A2A promotion: %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > 5*time.Second {
		t.Fatalf("tool-only read failure did not schedule a bounded retry: %+v", result)
	}
	live := liveAgent(t, a)
	route := servingRoute(t, a.Namespace, name)
	if live.Status.ActiveRevisionDigest != held.Status.CandidateRevisionDigest || route == nil ||
		route.Annotations[controller.RevisionDigestAnnotation] != held.Status.CandidateRevisionDigest {
		t.Fatal("tool-only read failure prevented the available candidate from taking A2A traffic")
	}
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available")
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyUnverifiable)
	if route := toolRouteExists(t, a.Namespace, name); route == nil || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("tool forwarding was not stopped when policy verification failed")
	}
}

func TestToolWithdrawalSurvivesTransitionToExternalAgent(t *testing.T) {
	const name = "tool-transition-external"
	a, r, old := publishedToolsAgent(t, name)
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime = nil
		a.Spec.External = &assaydv1alpha1.ExternalAgent{Endpoint: "https://agent.example.com"}
	})
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); route == nil || route.Generation <= old.Generation || len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("switching to external registration left the old managed route forwarding")
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolBindingUnsupported)
	acceptToolRoute(t, a.Namespace, name)
	reconcileOnce(t, r, a)
	if toolRouteExists(t, a.Namespace, name) != nil || toolPolicyExists(t, a.Namespace, name) != nil || liveAgent(t, a).Status.ToolPolicy != nil {
		t.Fatal("external registration discarded the verified tool withdrawal result")
	}
}

// prunedToolPublicationReader simulates an installed schema that does not
// round-trip publication coordinates while keeping the revision intent.
type prunedToolPublicationReader struct{ client.Reader }

func (r prunedToolPublicationReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, object, opts...); err != nil {
		return err
	}
	if agent, ok := object.(*assaydv1alpha1.Agent); ok {
		agent.Status.ToolPolicy = nil
	}
	return nil
}

func TestToolPublicationRequiresCoordinatesReadback(t *testing.T) {
	useBackend := "tool-publication-readback-backend"
	const name = "tool-publication-readback"
	mustCreateApprovedBackend(t, useBackend, "mcp.example.com", 8080)
	a, r, _ := servedNoneAgent(t, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: useBackend}, AllowedTools: []string{"echo"},
		}}
	})
	acceptToolRoute(t, a.Namespace, name)
	acceptToolPolicy(t, a.Namespace, name)
	r.Reader = prunedToolPublicationReader{Reader: k8s}
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 0 {
		t.Fatal("route started forwarding without reading back the publication coordinates")
	}
	r.Reader = k8s
	reconcileOnce(t, r, a)
	if route := toolRouteExists(t, a.Namespace, name); len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatal("route did not start forwarding after the coordinates were kept")
	}
}
