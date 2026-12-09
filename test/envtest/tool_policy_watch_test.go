// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Drive real manager events after publication. The deadline is shorter than
// its 15-second card recheck, so a periodic pass cannot stand in for the watch.
func TestForeignLimiterEventsWithdrawAndRestoreToolRoute(t *testing.T) {
	const name = "tool-watch-limiter"
	a, fixture, published := publishedToolsAgent(t, name)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)}, Cache: testCache(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	reads := &agentReads{Client: mgr.GetClient(), reads: map[types.NamespacedName]int{}}
	r, err := controller.NewAgentReconciler(reads, mgr.GetAPIReader(), mgr.GetScheme(),
		operatorNamespace, func() bool { return false }, labelAuthorityPresent,
		controller.InjectedEnvConfig{}, fixture.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	r.ToolAttestation = effectiveToolAttester{}
	r.CardFetchTimeout = 100 * time.Millisecond
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	runManager(t, mgr)
	ctx := context.Background()
	key := client.ObjectKeyFromObject(a)
	eventually(t, "the initial Agent reconcile", func() bool { return reads.count(key) > 0 })
	waitQuiet(t, reads, key)
	if route := toolRouteExists(t, a.Namespace, name); route == nil || len(route.Spec.Rules[0].BackendRefs) != 1 {
		t.Fatal("setup publication did not survive the initial manager reconcile")
	}
	foreign := controller.RenderToolPolicy(a.Name, a.Namespace, "foreign-owner", fixture.Gateway, []string{"echo"}, 5, published.Name)
	foreign.SetName("test-foreign-limiter-event")
	foreign.SetLabels(nil)
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		route := toolRouteExists(t, a.Namespace, name)
		c := condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied)
		return route != nil && len(route.Spec.Rules[0].BackendRefs) == 0 && c != nil &&
			c.Status == metav1.ConditionFalse && c.Reason == controller.ReasonToolPolicyOverridden, nil
	}); err != nil {
		t.Fatalf("the foreign limiter creation did not cause withdrawal: %v", err)
	}
	acceptToolRoute(t, a.Namespace, name)
	waitQuiet(t, reads, key)
	if err := k8s.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		route := toolRouteExists(t, a.Namespace, name)
		return route != nil && len(route.Spec.Rules[0].BackendRefs) == 1, nil
	}); err != nil {
		t.Fatalf("the foreign limiter deletion did not cause republication: %v", err)
	}
}
