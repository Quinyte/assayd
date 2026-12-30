// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 32: an Agent proves who it is before it uses an MCP server's tools.
// The gateway here is a fixture. test/e2e shows what a real one admits.

type fixedCallerKeys struct {
	keys    controller.ToolCallerKeySet
	current bool
}

func (f fixedCallerKeys) Current() (controller.ToolCallerKeySet, bool) { return f.keys, f.current }

func callerKeys(kid string) fixedCallerKeys {
	return fixedCallerKeys{current: true, keys: controller.ToolCallerKeySet{
		Issuer: "https://kubernetes.default.svc",
		JWKS:   `{"keys":[{"kty":"RSA","kid":"` + kid + `","n":"n","e":"AQAB"}]}`,
	}}
}

// republishTools plays the gateway through a withdrawal, the new policy and the
// new route, one report per pass.
func republishTools(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	for range 4 {
		reconcileOnce(t, r, a)
		if toolRouteExists(t, a.Namespace, a.Name) != nil {
			acceptToolRoute(t, a.Namespace, a.Name)
		}
		if toolPolicyExists(t, a.Namespace, a.Name) != nil {
			acceptToolPolicy(t, a.Namespace, a.Name)
		}
	}
	reconcileOnce(t, r, a)
}

func toolsForward(t *testing.T, a *assaydv1alpha1.Agent) bool {
	t.Helper()
	route := toolRouteExists(t, a.Namespace, a.Name)
	return route != nil && len(route.Spec.Rules) == 1 && len(route.Spec.Rules[0].BackendRefs) == 1
}

// callerCheckOf returns the subject rule and the keys of the live tool policy.
func callerCheckOf(t *testing.T, a *assaydv1alpha1.Agent) (rule, keys string) {
	t.Helper()
	policy := toolPolicyExists(t, a.Namespace, a.Name)
	if policy == nil {
		t.Fatal("there is no tool policy")
	}
	return callerCheckIn(t, policy)
}

func callerCheckIn(t *testing.T, policy *unstructured.Unstructured) (rule, keys string) {
	t.Helper()
	rules, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "traffic", "authorization", "policy", "matchExpressions")
	providers, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "jwtAuthentication", "providers")
	if len(rules) == 0 && len(providers) == 0 {
		return "", ""
	}
	if len(rules) != 1 || len(providers) != 1 {
		t.Fatalf("the tool policy holds half a caller check: %v, %v", rules, providers)
	}
	keys, _, _ = unstructured.NestedString(providers[0].(map[string]any), "jwks", "inline")
	return rules[0], keys
}

// callerAgent is an Agent that opts in from its first revision and is published.
func callerAgent(t *testing.T, name string) (*assaydv1alpha1.Agent, *controller.AgentReconciler) {
	t.Helper()
	backend := name + "-backend"
	mustCreateApprovedBackend(t, backend, "mcp.example.com", 8080)
	a := mustCreateAgent(t, newNamespace(t), name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"echo"},
			CallerAuth: assaydv1alpha1.ToolCallerServiceAccountToken,
		}}
	})
	r, _ := createReconciler()
	r.InjectedEnv.GatewayURL = "http://gateway.test"
	r.ToolCallerKeys = callerKeys("one")
	promote(t, r, a)
	acceptRoute(t, a.Namespace, name)
	republishTools(t, r, a)
	if !toolsForward(t, a) {
		t.Fatalf("setup: the tool route does not forward: %+v", condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied))
	}
	return liveAgent(t, a), r
}

func workloadOf(t *testing.T, a *assaydv1alpha1.Agent) *appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	key := client.ObjectKey{Namespace: runNS(a.Namespace), Name: controller.WorkloadName(a.Name, revision.MustHash(liveAgent(t, a).Spec))}
	if err := k8s.Get(context.Background(), key, &d); err != nil {
		t.Fatalf("read workload: %v", err)
	}
	return &d
}

func callerAccount(t *testing.T, a *assaydv1alpha1.Agent) *corev1.ServiceAccount {
	t.Helper()
	var sa corev1.ServiceAccount
	key := client.ObjectKey{Namespace: runNS(a.Namespace), Name: "assayd-agent-" + a.Name}
	if err := k8s.Get(context.Background(), key, &sa); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		t.Fatal(err)
	}
	return &sa
}

func TestAnOptedInAgentRunsAsItsOwnAccountAndIsTheOnlyCaller(t *testing.T) {
	a, r := callerAgent(t, "caller-own")

	sa := callerAccount(t, a)
	if sa == nil {
		t.Fatal("no ServiceAccount was created")
	}
	wantLabels := map[string]string{
		controller.LabelAgent: a.Name, controller.LabelAgentNamespace: a.Namespace, controller.LabelAgentUID: string(a.UID),
	}
	if !reflect.DeepEqual(sa.Labels, wantLabels) || sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Errorf("ServiceAccount labels %v, automount %v; want %v and false", sa.Labels, sa.AutomountServiceAccountToken, wantLabels)
	}

	d := workloadOf(t, a)
	pod := d.Spec.Template.Spec
	if pod.ServiceAccountName != sa.Name {
		t.Errorf("the Pods run as %q, want %q", pod.ServiceAccountName, sa.Name)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the Pods would also get the API server's token")
	}
	hour, mode := int64(3600), int32(0o644)
	host := controller.ToolHostname(a.Name, a.Namespace, controller.DefaultGatewayHostnameSuffix)
	wantVolumes := []corev1.Volume{{Name: "assayd-tool-token", VolumeSource: corev1.VolumeSource{
		Projected: &corev1.ProjectedVolumeSource{DefaultMode: &mode, Sources: []corev1.VolumeProjection{{
			ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: host, ExpirationSeconds: &hour, Path: "token"},
		}}},
	}}}
	if !reflect.DeepEqual(pod.Volumes, wantVolumes) {
		t.Errorf("volumes are %+v, want %+v", pod.Volumes, wantVolumes)
	}
	wantMounts := []corev1.VolumeMount{{Name: "assayd-tool-token", MountPath: "/var/run/secrets/assayd.dev/tool-token", ReadOnly: true}}
	if !reflect.DeepEqual(pod.Containers[0].VolumeMounts, wantMounts) {
		t.Errorf("mounts are %+v, want %+v", pod.Containers[0].VolumeMounts, wantMounts)
	}
	if got := containerEnv(t, a.Namespace, d.Name)[controller.EnvToolTokenFile]; got != "/var/run/secrets/assayd.dev/tool-token/token" {
		t.Errorf("%s = %q", controller.EnvToolTokenFile, got)
	}

	rule, keys := callerCheckOf(t, a)
	subject := "system:serviceaccount:" + runNS(a.Namespace) + ":" + sa.Name
	if want := `jwt.iss == "https://kubernetes.default.svc" && jwt.sub == "` + subject + `" && "` + host + `" in jwt.aud`; rule != want {
		t.Errorf("caller rule is %s\nwant %s", rule, want)
	}
	if keys != callerKeys("one").keys.JWKS {
		t.Errorf("the policy holds keys %s", keys)
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if want := "only ServiceAccount " + runNS(a.Namespace) + "/" + sa.Name + " may call"; !strings.Contains(c.Message, want) {
		t.Errorf("message %q does not say %q", c.Message, want)
	}

	// A settled Agent writes nothing: a field left to defaulting would make every
	// pass write the Deployment again.
	reconcileOnce(t, r, a)
	counter := &countingClient{Client: r.Client}
	r.Client = counter
	reconcileOnce(t, r, a)
	if n := counter.count(); n != 0 {
		t.Errorf("a pass over an unchanged Agent made %d writes", n)
	}
	if !toolsForward(t, a) {
		t.Error("an unchanged Agent lost its tool route")
	}
}

// Without the field nothing changes but one clause of the message, which is
// also how an install shows an Agent CRD too old to hold the field.
func TestAnAgentThatDoesNotOptInKeepsTheDefaultAccount(t *testing.T) {
	a, r, _ := publishedToolsAgent(t, "caller-none")
	r.InjectedEnv.GatewayURL = "http://gateway.test"
	r.ToolCallerKeys = callerKeys("one")
	reconcileOnce(t, r, a)
	if callerAccount(t, a) != nil {
		t.Error("a ServiceAccount was created for an Agent that did not ask for the check")
	}
	d := workloadOf(t, a)
	if pod := d.Spec.Template.Spec; pod.ServiceAccountName != "default" || len(pod.Volumes) != 0 || len(pod.Containers[0].VolumeMounts) != 0 {
		t.Errorf("the Pods changed: account %q, volumes %v, mounts %v", pod.ServiceAccountName, pod.Volumes, pod.Containers[0].VolumeMounts)
	}
	if v, ok := containerEnv(t, a.Namespace, d.Name)[controller.EnvToolTokenFile]; ok {
		t.Errorf("%s = %q was injected", controller.EnvToolTokenFile, v)
	}
	if rule, _ := callerCheckOf(t, a); rule != "" {
		t.Errorf("the policy checks the caller: %s", rule)
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if !strings.Contains(c.Message, "the caller is not checked") {
		t.Errorf("message %q does not say that the caller is not checked", c.Message)
	}
}

// A ServiceAccount somebody else made may already hold roles, or be another
// workload's. The Agent does not run as it, and teardown leaves it.
func TestAForeignServiceAccountIsNotUsedOrDeleted(t *testing.T) {
	ctx := context.Background()
	const name = "caller-foreign"
	a := mustCreateAgent(t, newNamespace(t), name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "b"}, AllowedTools: []string{"echo"},
			CallerAuth: assaydv1alpha1.ToolCallerServiceAccountToken,
		}}
	})
	r, _ := createReconciler()
	r.InjectedEnv.GatewayURL = "http://gateway.test"
	r.ToolCallerKeys = callerKeys("one")

	// The run namespace must exist first. Let one pass make it, then undo what
	// that pass made of the workload.
	settle(t, r, a)
	d := workloadOf(t, a)
	if err := k8s.Delete(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, callerAccount(t, a)); err != nil {
		t.Fatal(err)
	}
	foreign := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: runNS(a.Namespace), Name: "assayd-agent-" + name}}
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Error("nothing watches ServiceAccounts, and no later pass was asked for")
	}
	c := condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, controller.CondReasonToolCallerAccountNotOwned)
	if !strings.Contains(c.Message, runNS(a.Namespace)+"/assayd-agent-"+name) {
		t.Errorf("message %q does not name the ServiceAccount", c.Message)
	}
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, controller.CondReasonToolCallerAccountNotOwned)
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(d), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("a Deployment was created beside a foreign ServiceAccount: %v", err)
	}

	// Teardown leaves it.
	if err := k8s.Delete(ctx, liveAgent(t, a)); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
		t.Fatalf("setup: the Agent was not torn down: %v", err)
	}
	if callerAccount(t, a) == nil {
		t.Error("teardown deleted a ServiceAccount it did not create")
	}
}

func TestTeardownDeletesTheAgentsAccount(t *testing.T) {
	ctx := context.Background()
	a, r := callerAgent(t, "caller-teardown")
	if err := k8s.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	confirmWithdrawal(t, r, a)
	for range 5 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &assaydv1alpha1.Agent{}); !apierrors.IsNotFound(err) {
		t.Fatalf("setup: the Agent was not torn down: %v", err)
	}
	if sa := callerAccount(t, a); sa != nil {
		t.Error("teardown left the Agent's ServiceAccount, which an Agent made later under this name would find")
	}
}

// Opting in is a new revision. While no keys can be read, its unchecked route is
// withdrawn: a check that was asked for must never quietly not be there.
func TestOptingInWithoutKeysWithdrawsTheUncheckedRoute(t *testing.T) {
	a, r, _ := publishedToolsAgent(t, "caller-nokeys")
	r.InjectedEnv.GatewayURL = "http://gateway.test"
	r.ToolCallerKeys = fixedCallerKeys{}
	unchecked := liveAgent(t, a).Status.ActiveRevisionDigest
	reconcileOnce(t, r, a)
	// The gateway's address is new in the Pod template, and the rollback below
	// needs a count from after that write (design 02 A94).
	markAvailable(t, a.Namespace, workloadOf(t, a).Name, 1)
	if !toolsForward(t, a) {
		t.Fatal("missing keys withdrew the route of an Agent that did not opt in")
	}

	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Tools[0].CallerAuth = assaydv1alpha1.ToolCallerServiceAccountToken
	})
	settle(t, r, a)
	if !toolsForward(t, a) {
		t.Fatal("a candidate that serves nothing yet withdrew the serving revision's route")
	}
	markAvailable(t, a.Namespace, workloadOf(t, a).Name, 1)
	reconcileOnce(t, r, a)
	reconcileOnce(t, r, a)
	if liveAgent(t, a).Status.ActiveRevisionDigest == unchecked {
		t.Fatal("setup: the opted-in revision was not promoted")
	}
	if toolsForward(t, a) {
		t.Error("the route still forwards without the check that the serving revision asks for")
	}
	condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolCallerKeysUnavailable)
	republishTools(t, r, a)
	if toolsForward(t, a) {
		t.Error("the route forwards again with no keys to check a caller with")
	}

	// The keys arrive.
	r.ToolCallerKeys = callerKeys("one")
	republishTools(t, r, a)
	if rule, _ := callerCheckOf(t, a); !toolsForward(t, a) || rule == "" {
		t.Errorf("with keys: forwards %v, caller rule %q; want the checked route", toolsForward(t, a), rule)
	}

	// A rollback to the revision that did not ask for the check removes it and
	// says so (design 32 §3).
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: unchecked}
	})
	republishTools(t, r, a)
	if got := liveAgent(t, a).Status.ActiveRevisionDigest; got != unchecked {
		t.Fatalf("setup: the rollback serves %s, want %s", got, unchecked)
	}
	if rule, _ := callerCheckOf(t, a); !toolsForward(t, a) || rule != "" {
		t.Errorf("after the rollback: forwards %v, caller rule %q; want an unchecked route", toolsForward(t, a), rule)
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if !strings.Contains(c.Message, "the caller is not checked") {
		t.Errorf("message %q does not say that the caller is not checked", c.Message)
	}
	if callerAccount(t, a) == nil {
		t.Error("the rollback deleted the ServiceAccount that going forward again needs")
	}
}

// A checked route outlives an API server that stops answering, and says that
// its keys may be old. New keys replace it by way of a withdrawal.
func TestACheckedRouteSurvivesUnreadableKeys(t *testing.T) {
	a, r := callerAgent(t, "caller-stale")
	const stale = "no fresh read of the cluster's token keys"
	route := toolRouteExists(t, a.Namespace, a.Name)
	policy := toolPolicyExists(t, a.Namespace, a.Name)
	for name, keys := range map[string]controller.ToolCallerKeys{
		"a later read failed":        fixedCallerKeys{keys: callerKeys("one").keys},
		"a restart that reads none":  fixedCallerKeys{},
		"a gateway without a reader": nil,
	} {
		r.ToolCallerKeys = keys
		reconcileOnce(t, r, a)
		if got := toolRouteExists(t, a.Namespace, a.Name); got == nil || got.Generation != route.Generation {
			t.Errorf("%s: the route changed", name)
		}
		if got := toolPolicyExists(t, a.Namespace, a.Name); got == nil || got.GetGeneration() != policy.GetGeneration() {
			t.Errorf("%s: the policy changed", name)
		}
		c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
		if !strings.Contains(c.Message, stale) {
			t.Errorf("%s: message %q does not say %q", name, c.Message, stale)
		}
	}

	r.ToolCallerKeys = callerKeys("two")
	reconcileOnce(t, r, a)
	if toolsForward(t, a) {
		t.Error("the policy's keys would be replaced under a route that forwards")
	}
	republishTools(t, r, a)
	if _, keys := callerCheckOf(t, a); !toolsForward(t, a) || keys != callerKeys("two").keys.JWKS {
		t.Errorf("after the rotation: forwards %v with keys %s", toolsForward(t, a), keys)
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if strings.Contains(c.Message, stale) {
		t.Errorf("message %q still says the keys are old", c.Message)
	}
}

// foreignTraffic is a policy somebody else wrote, on the whole Gateway or on
// one route.
func foreignTraffic(name, route, inheritance string, traffic map[string]any) *unstructured.Unstructured {
	p := controller.NewAgentgatewayPolicy()
	p.SetNamespace(suiteGatewayNamespace)
	p.SetName(name)
	target := map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": suiteGatewayName}
	if route != "" {
		target["kind"], target["name"] = "HTTPRoute", route
	}
	spec := map[string]any{"targetRefs": []any{target}, "traffic": traffic}
	if inheritance != "" {
		spec["strategy"] = map[string]any{"inheritance": inheritance}
	}
	p.Object["spec"] = spec
	return p
}

func allowEveryone() map[string]any {
	return map[string]any{"authorization": map[string]any{
		"action": "Allow", "policy": map[string]any{"matchExpressions": []any{"true"}},
	}}
}

// An authorization policy with inheritance Override takes our rule away in the
// gateway, so an Agent that asked for the check loses its route instead. One
// that did not ask is left as it was before this release.
func TestAnOverridingAuthorizationWithdrawsOnlyAnOptedInAgent(t *testing.T) {
	ctx := context.Background()
	a, r := callerAgent(t, "caller-override")
	plain, plainR, _ := publishedToolsAgent(t, "caller-override-plain")

	foreign := foreignTraffic("test-caller-override", "", "Override", allowEveryone())
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	reconcileOnce(t, r, a)
	if toolsForward(t, a) {
		t.Error("the route still forwards beside a policy that removes its caller check")
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyOverridden)
	if !strings.Contains(c.Message, foreign.GetName()) {
		t.Errorf("message %q does not name the policy", c.Message)
	}
	republishTools(t, r, a)
	if toolsForward(t, a) {
		t.Error("the route was published again while the policy is still there")
	}
	reconcileOnce(t, plainR, plain)
	if !toolsForward(t, plain) {
		t.Error("an Agent that did not opt in lost its tools")
	}
	if err := k8s.Delete(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	republishTools(t, r, a)
	if !toolsForward(t, a) {
		t.Error("the route did not come back once the policy was gone")
	}
}

// Before the candidate's material is resolved, only the pass over the recorded
// publication runs, so it must look for an overriding policy as well.
func TestAnOverridingAuthorizationWithdrawsWithAnUnresolvedCandidate(t *testing.T) {
	ctx := context.Background()
	a, r := callerAgent(t, "caller-override-early")
	foreign := foreignTraffic("test-caller-override-early", toolRouteExists(t, a.Namespace, a.Name).Name, "Override", allowEveryone())
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "missing-for-caller-override"},
		}}}
	})
	reconcileOnce(t, r, a)
	if toolsForward(t, a) {
		t.Error("an unresolved candidate kept the route forwarding beside a policy that removes its caller check")
	}
}

// The same early pass must also notice that the cluster's keys changed: a removed
// key would otherwise stay trusted for as long as the candidate is unresolved.
func TestAKeyChangeWithdrawsWithAnUnresolvedCandidate(t *testing.T) {
	a, r := callerAgent(t, "caller-keys-early")
	mustEdit(t, a, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "missing-for-caller-keys"},
		}}}
	})
	reconcileOnce(t, r, a)
	if !toolsForward(t, a) {
		t.Fatal("setup: the unresolved candidate alone withdrew the route")
	}
	r.ToolCallerKeys = callerKeys("two")
	reconcileOnce(t, r, a)
	if toolsForward(t, a) {
		t.Error("the route still trusts a key that the cluster no longer has")
	}
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, controller.ReasonToolPolicyPending)
	if !strings.Contains(c.Message, "keys changed") {
		t.Errorf("message %q does not say that the keys changed", c.Message)
	}
}

// Another token check on the route cannot admit another caller, but it can
// refuse this Agent, so the status names it.
func TestAnotherTokenCheckOnTheRouteIsReported(t *testing.T) {
	ctx := context.Background()
	a, r := callerAgent(t, "caller-tokencheck")
	foreign := foreignTraffic("test-caller-tokencheck", toolRouteExists(t, a.Namespace, a.Name).Name, "", map[string]any{
		"jwtAuthentication": map[string]any{"mode": "Strict", "providers": []any{map[string]any{
			"issuer": "https://other.example", "jwks": map[string]any{"inline": callerKeys("other").keys.JWKS},
		}}},
	})
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	reconcileOnce(t, r, a)
	c := condIs(t, a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
	if !strings.Contains(c.Message, "may refuse it") || !strings.Contains(c.Message, foreign.GetName()) {
		t.Errorf("message %q does not report the other token check", c.Message)
	}
}

// The manager wakes an opted-in Agent for new keys, and for a policy that sets
// only a token check or only authorization. The waits are shorter than the 15-second card recheck, so
// a periodic pass cannot stand in for either.
func TestKeyChangesAndAuthorizationPoliciesReachTheAgent(t *testing.T) {
	ctx := context.Background()
	a, fixture := callerAgent(t, "caller-events")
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
		fixture.InjectedEnv, fixture.Gateway)
	if err != nil {
		t.Fatal(err)
	}
	r.ToolAttestation = effectiveToolAttester{}
	r.CardFetchTimeout = 100 * time.Millisecond

	// The real reader over a fake API server that starts with the published keys.
	// The test calls Refresh itself; the interval never comes.
	kid := "one"
	keys := controller.NewToolCallerKeyReader(func(_ context.Context, path string) ([]byte, error) {
		switch path {
		case "/.well-known/openid-configuration":
			return []byte(`{"issuer":"https://kubernetes.default.svc"}`), nil
		case "/openid/v1/jwks":
			return []byte(callerKeys(kid).keys.JWKS), nil
		}
		return nil, errors.New("unexpected path " + path)
	})
	keys.Refresh(ctx)
	r.ToolCallerKeys = keys
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	runManager(t, mgr)
	key := client.ObjectKeyFromObject(a)
	eventually(t, "the initial Agent reconcile", func() bool { return reads.count(key) > 0 })
	waitQuiet(t, reads, key)
	if !toolsForward(t, a) {
		t.Fatal("setup: the published route did not survive the first passes")
	}

	within := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("within 5 seconds %s", what)
			}
		}
	}
	kid = "two"
	keys.Refresh(ctx)
	within("a key change did not withdraw the route", func() bool { return !toolsForward(t, a) })
	acceptToolRoute(t, a.Namespace, a.Name)
	within("the new keys did not reach the policy", func() bool {
		_, jwks := callerCheckOf(t, a)
		return jwks == callerKeys("two").keys.JWKS
	})
	acceptToolPolicy(t, a.Namespace, a.Name)
	acceptToolRoute(t, a.Namespace, a.Name)
	within("the route did not come back after the key change", func() bool { return toolsForward(t, a) })
	acceptToolRoute(t, a.Namespace, a.Name)
	waitQuiet(t, reads, key)

	tokenCheck := foreignTraffic("test-caller-events-token", toolRouteExists(t, a.Namespace, a.Name).Name, "", map[string]any{
		"jwtAuthentication": map[string]any{"mode": "Strict", "providers": []any{map[string]any{
			"issuer": "https://other.example", "jwks": map[string]any{"inline": callerKeys("other").keys.JWKS},
		}}},
	})
	if err := k8s.Create(ctx, tokenCheck); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), tokenCheck) })
	within("another token check on the route was not reported", func() bool {
		c := condition(liveAgent(t, a), assaydv1alpha1.CondToolPolicyApplied)
		return c != nil && strings.Contains(c.Message, tokenCheck.GetName())
	})
	waitQuiet(t, reads, key)

	foreign := foreignTraffic("test-caller-events", "", "Override", allowEveryone())
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), foreign) })
	within("an overriding authorization policy did not withdraw the route", func() bool { return !toolsForward(t, a) })
}

// The API server's own answers are ones the reader accepts, at the paths it
// asks for.
func TestTheRealAPIServerServesUsableKeys(t *testing.T) {
	clients, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	keys := controller.NewToolCallerKeyReader(func(ctx context.Context, path string) ([]byte, error) {
		return clients.RESTClient().Get().AbsPath(path).DoRaw(ctx)
	})
	keys.Refresh(context.Background())
	got, current := keys.Current()
	if !current || got.Issuer == "" || !strings.Contains(got.JWKS, `"kid":"`) {
		t.Errorf("read %+v, current %v", got, current)
	}
}
