// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 37, the calling side: what the Pods of an Agent with spec.agents get.

func calls(names ...string) []assaydv1alpha1.CalledAgent {
	var out []assaydv1alpha1.CalledAgent
	for _, n := range names {
		out = append(out, assaydv1alpha1.CalledAgent{Name: n})
	}
	return out
}

// tokenVolume is a projected volume with one token per audience, with every
// defaulted field written out.
func tokenVolume(name string, pathByAudience ...string) corev1.Volume {
	hour, mode := int64(3600), int32(0o644)
	src := &corev1.ProjectedVolumeSource{DefaultMode: &mode}
	for i := 0; i < len(pathByAudience); i += 2 {
		src.Sources = append(src.Sources, corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
			Audience: pathByAudience[i], ExpirationSeconds: &hour, Path: pathByAudience[i+1]}})
	}
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: src}}
}

func TestAnAgentThatCallsOthersHoldsATokenForEach(t *testing.T) {
	const tokenDir = "/var/run/secrets/assayd.dev/agent-tokens"
	a := mustCreateAgent(t, newNamespace(t), "calls-two", func(a *assaydv1alpha1.Agent) { a.Spec.Agents = calls("billing", "audit") })
	r, _ := createReconciler()
	r.Gateway.ServingURL = "http://serving.test:8080"
	r.InjectedEnv.GatewayURL = "http://tools.test:8081"
	settle(t, r, a)

	sa := callerAccount(t, a)
	if sa == nil {
		t.Fatal("no ServiceAccount was created")
	}
	d := workloadOf(t, a)
	pod := d.Spec.Template.Spec
	if pod.ServiceAccountName != sa.Name || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Errorf("the Pods run as %q, automount %v; want %q and false", pod.ServiceAccountName, pod.AutomountServiceAccountToken, sa.Name)
	}
	host := func(name string) string {
		return name + "." + a.Namespace + ".agents." + controller.DefaultGatewayHostnameSuffix
	}
	want := []corev1.Volume{tokenVolume("assayd-agent-tokens", host("audit"), host("audit"), host("billing"), host("billing"))}
	if !reflect.DeepEqual(pod.Volumes, want) {
		t.Errorf("volumes are %+v, want %+v", pod.Volumes, want)
	}
	wantMounts := []corev1.VolumeMount{{Name: "assayd-agent-tokens", MountPath: tokenDir, ReadOnly: true}}
	if !reflect.DeepEqual(pod.Containers[0].VolumeMounts, wantMounts) {
		t.Errorf("mounts are %+v, want %+v", pod.Containers[0].VolumeMounts, wantMounts)
	}
	env := containerEnv(t, a.Namespace, d.Name)
	if env["ASSAYD_AGENT_GATEWAY_URL"] != "http://serving.test:8080" || env["ASSAYD_AGENT_TOKEN_DIR"] != tokenDir {
		t.Errorf("the Pods are told %q and %q", env["ASSAYD_AGENT_GATEWAY_URL"], env["ASSAYD_AGENT_TOKEN_DIR"])
	}
	if _, ok := env[controller.EnvToolTokenFile]; ok {
		t.Error("the Pods are told of a tool token they do not have")
	}

	// A settled Agent writes nothing, and neither does a reordered list.
	counter := &countingClient{Client: r.Client}
	r.Client = counter
	reconcileOnce(t, r, a)
	if n := counter.count(); n != 0 {
		t.Errorf("a pass over an unchanged Agent made %d writes", n)
	}
	r.Client = counter.Client
	editAgent(t, a, func(live *assaydv1alpha1.Agent) { live.Spec.Agents = calls("audit", "billing") })
	settle(t, r, a)
	if after := workloadOf(t, a); after.UID != d.UID || after.Generation != d.Generation {
		t.Errorf("reordering the list changed the Deployment: %s generation %d, was %s generation %d",
			after.Name, after.Generation, d.Name, d.Generation)
	}
}

// Design 37 D10: a token for a tool and one for an Agent are of one account and
// made out to different hosts, in volumes of their own. The tool's volume is as
// it is without spec.agents.
func TestAnAgentMayCallItsToolsAndOtherAgents(t *testing.T) {
	a, r := callerAgent(t, "calls-both")
	before := workloadOf(t, a).Spec.Template.Spec
	editAgent(t, a, func(live *assaydv1alpha1.Agent) { live.Spec.Agents = calls("billing") })
	settle(t, r, a)
	pod := workloadOf(t, a).Spec.Template.Spec
	if pod.ServiceAccountName != "assayd-agent-"+a.Name {
		t.Errorf("the Pods run as %q", pod.ServiceAccountName)
	}
	host := "billing." + a.Namespace + ".agents." + controller.DefaultGatewayHostnameSuffix
	if want := append(before.Volumes, tokenVolume("assayd-agent-tokens", host, host)); !reflect.DeepEqual(pod.Volumes, want) {
		t.Errorf("volumes are %+v, want %+v", pod.Volumes, want)
	}
	want := append(before.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "assayd-agent-tokens", MountPath: "/var/run/secrets/assayd.dev/agent-tokens", ReadOnly: true})
	if !reflect.DeepEqual(pod.Containers[0].VolumeMounts, want) {
		t.Errorf("mounts are %+v, want %+v", pod.Containers[0].VolumeMounts, want)
	}
}

// With the gateway disabled there is nobody to call and nothing to prove, so
// the Pods are those of an Agent without the list.
func TestCallingOthersWithTheGatewayDisabledChangesNoPod(t *testing.T) {
	a := mustCreateAgent(t, newNamespace(t), "calls-nogw", func(a *assaydv1alpha1.Agent) { a.Spec.Agents = calls("billing") })
	r, _ := createReconciler()
	r.Gateway.Enabled = false
	settle(t, r, a)
	d := workloadOf(t, a)
	if pod := d.Spec.Template.Spec; pod.ServiceAccountName != "default" || len(pod.Volumes) != 0 || callerAccount(t, a) != nil {
		t.Errorf("account %q, volumes %v, ServiceAccount %v", pod.ServiceAccountName, pod.Volumes, callerAccount(t, a))
	}
	for name := range containerEnv(t, a.Namespace, d.Name) {
		if strings.HasPrefix(name, "ASSAYD_AGENT_") {
			t.Errorf("%s is injected", name)
		}
	}
}

// An account that somebody else made may hold roles, and other Agents may list
// this one: its Pods must not start under that account.
func TestAForeignAccountStopsAnAgentThatCallsOthers(t *testing.T) {
	ctx := context.Background()
	a := mustCreateAgent(t, newNamespace(t), "calls-foreign", nil)
	r, _ := createReconciler()
	settle(t, r, a)
	foreign := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: runNS(a.Namespace), Name: "assayd-agent-" + a.Name}}
	if err := k8s.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	editAgent(t, a, func(live *assaydv1alpha1.Agent) { live.Spec.Agents = calls("billing") })
	for range 3 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}); err != nil {
			t.Fatal(err)
		}
	}
	c := condIs(t, a, assaydv1alpha1.CondDegraded, metav1.ConditionTrue, controller.CondReasonToolCallerAccountNotOwned)
	if !strings.Contains(c.Message, foreign.Name) {
		t.Errorf("message %q does not name the ServiceAccount", c.Message)
	}
	var made appsv1.DeploymentList
	if err := k8s.List(ctx, &made, client.InNamespace(runNS(a.Namespace))); err != nil {
		t.Fatal(err)
	}
	if len(made.Items) != 1 || made.Items[0].Spec.Template.Spec.ServiceAccountName != "default" {
		t.Errorf("want only the first revision's Deployment, under the default ServiceAccount: %d Deployments", len(made.Items))
	}
}
