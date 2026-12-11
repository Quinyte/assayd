// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 07 A10: measure ingress under the operator's own policy, on a CNI
// that enforces it. The regular suite (including the direct Service test) runs
// with the chart's default opt-out; the harness enables it for this test alone.
func TestTheGatewayIsTheOnlyWayIn(t *testing.T) {
	requireCluster(t)
	phase := os.Getenv("ASSAYD_E2E_INGRESS_PHASE")
	if os.Getenv("ASSAYD_E2E_NETPOL_ENFORCED") == "" {
		if phase != "" {
			t.Fatal("ingress phase started without a declared enforcing CNI")
		}
		t.Skip("NetworkPolicy enforcement UNVERIFIED, not passed: " + os.Getenv("ASSAYD_E2E_NETPOL_SKIP"))
	}
	if phase == "" {
		t.Skip("operator ingress policy is tested separately after the opt-out suite")
	}
	if phase != "baseline" && phase != "enforced" {
		t.Fatalf("unknown ingress phase %q", phase)
	}
	requireOperator(t)
	img := os.Getenv("ASSAYD_E2E_RESPONDER_IMAGE")
	gwNS, gwName := os.Getenv("ASSAYD_E2E_GATEWAY_NS"), os.Getenv("ASSAYD_E2E_GATEWAY_NAME")
	operatorNS, baseline := os.Getenv("ASSAYD_E2E_OPERATOR_NS"), os.Getenv("ASSAYD_E2E_INGRESS_BASELINE")
	if img == "" || gwNS == "" || gwName == "" || operatorNS == "" || baseline == "" {
		t.Fatal("ingress phase requires the responder image, Gateway, operator namespace and baseline file")
	}
	ctx := context.Background()
	const name, agentNS = "onlygw", "assayd-e2e"
	ensureNamespace(t, ctx, agentNS)
	a := gatedAgent(name, img, "")
	a.Spec.Gates = nil
	if phase == "baseline" {
		// Intentionally leave this Agent running across the upgrade. The
		// harness runs both phases only on disposable clusters.
		if err := k8s.Create(ctx, a); err != nil {
			t.Fatalf("create ingress baseline Agent: %v", err)
		}
	} else if err := k8s.Get(ctx, types.NamespacedName{Namespace: agentNS, Name: name}, a); err != nil {
		t.Fatalf("read the same Agent after opt-in: %v", err)
	}
	wl := controller.WorkloadName(name, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, wl, 4*time.Minute)
	runNS := controller.RunNamespaceName(agentNS)
	var svc corev1.Service
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: wl}, &svc); err != nil {
		t.Fatalf("read revision Service: %v", err)
	}
	if net.ParseIP(svc.Spec.ClusterIP) == nil {
		t.Fatalf("revision Service lacks a live ClusterIP: %q", svc.Spec.ClusterIP)
	}
	direct := "http://" + net.JoinHostPort(svc.Spec.ClusterIP, "8080") + "/healthz"
	identity := string(svc.UID) + " " + direct
	if phase == "enforced" {
		earlier, err := os.ReadFile(baseline)
		if err != nil || string(earlier) != identity {
			t.Fatalf("revision Service changed across the upgrade: baseline %q (%v), now %q", earlier, err, identity)
		}
		policyKey := types.NamespacedName{Namespace: runNS, Name: "assayd-ingress"}
		if err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
			var policy networkingv1.NetworkPolicy
			err := k8s.Get(ctx, policyKey, &policy)
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return err == nil, err
		}); err != nil {
			t.Fatalf("read operator-materialized ingress policy: %v", err)
		}
	}
	for _, probe := range []struct{ name, namespace string }{
		{"npdirect", agentNS}, {"np-wrong-proxy", gwNS}, {"np-wrong-operator", operatorNS},
	} {
		outcome := probeSettled(t, ctx, probe.namespace, probe.name+"-"+phase, direct)
		t.Logf("%s: %s/%s -> %s: HTTP:connects:exit %s", phase, probe.namespace, probe.name, direct, outcome)
		if phase == "baseline" && outcome != "200:1:0" {
			t.Fatalf("source %s/%s: want direct baseline HTTP 200, got HTTP:connects:exit %q", probe.namespace, probe.name, outcome)
		}
		if phase == "enforced" && outcome != "000:0:7" && outcome != "000:0:28" {
			t.Fatalf("source %s/%s: want refusal or timeout before TCP connection, got HTTP:connects:exit %q", probe.namespace, probe.name, outcome)
		}
	}
	if phase == "baseline" {
		if err := os.WriteFile(baseline, []byte(identity), 0600); err != nil {
			t.Fatalf("record matched ingress baseline: %v", err)
		}
		return
	}

	// The same revision now answers through its operator-emitted Gateway route.
	route := waitForPublishedRoute(t, ctx, name, 3*time.Minute)
	assertRouteAccepted(t, ctx, route, wl)
	host := emittedHostname(t, name, "assayd-e2e")
	gwSvc := gatewayService(t, ctx, gwNS, gwName)
	ensureAPIKeys(t, ctx)
	body := askThroughGateway(t, ctx, "npgw",
		fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gwSvc, gwNS)+a2aSendMessage,
		host, sendMessage("through the only way in"))
	if agent, _ := completedTask(t, body); agent != name {
		t.Fatalf("the gateway did not answer while the policy was on, so the policy blocks the "+
			"path it is supposed to permit: %s", body)
	}

	// This new Agent has never been carded or evaluated while ingress was off.
	const candidate = "onlygw-gated"
	applyGateSuite(t, ctx, candidate+"-suite")
	fresh := gatedAgent(candidate, img, candidate+"-suite")
	createAgent(t, ctx, fresh)
	assertOperatorRegistersUnderPolicy(t, ctx, fresh)
	waitForVerdict(t, ctx, candidate, fresh.Spec, assaydv1alpha1.EvalVerdictPassed, 2*time.Minute)
}

func assertOperatorRegistersUnderPolicy(t *testing.T, ctx context.Context, a *assaydv1alpha1.Agent) {
	t.Helper()
	var live assaydv1alpha1.Agent
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: a.Name}, &live); err == nil {
			// A registered card, not merely an attempt: a FAILED fetch also writes an
			// entry, with an empty digest, and that is exactly what a policy blocking
			// the operator would produce. Breaking on any entry would turn this test
			// green on the failure it exists to catch.
			if len(live.Status.Cards) > 0 && live.Status.Cards[0].Digest != "" {
				return
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("the operator never registered a card while the ingress policy was in force, so "+
		"the policy blocks the operator's card fetch (design 07 A5.4: a policy that forgets "+
		"the operator makes every candidate fail registration and looks like a card bug); "+
		"cards=%+v phase=%q", live.Status.Cards, live.Status.Phase)
}

// probeSettled asks for a URL from a Pod that has been running for a while and
// returns HTTP status, number of TCP connections, and curl exit code. The
// caller uses a literal Service IP, and an HTTP timeout after connecting is
// not evidence of network isolation.
//
// **The settle is the whole point, and it was measured.** kube-router programs
// a NetworkPolicy's allow rules from the SOURCE Pod's address, so a Pod that
// connects the instant it starts can be refused before its own rule exists. In
// the spike behind this file an allow-listed namespace was refused three times
// in a row that way — including with `namespaceSelector: {}`, which permits
// everything — and was served immediately from a Pod that had been up for ten
// seconds. httpInClusterHost curls on start and papers over this with retries,
// which is right for a POSITIVE assertion and silently fatal for a negative
// one: without the settle, a denial proves the race, not the policy.
func probeSettled(t *testing.T, ctx context.Context, namespace, tag, url string) string {
	t.Helper()
	const settle = 15
	// Always exits 0, so the code lands in the termination message whether the
	// request was served or refused; a non-zero exit would abort the caller and
	// a refusal is this helper's expected result half the time.
	cmd := fmt.Sprintf("sleep %d; code=$(curl -sS --noproxy '*' --max-time 10 -o /dev/null -w '%%{http_code}:%%{num_connects}' \"$1\"); rc=$?; "+
		"printf '%%s:%%s' \"$code\" \"$rc\" > /dev/termination-log", settle)

	name := "settled-" + tag
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr(true), RunAsUser: ptr(int64(100)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    "curl",
				Image:   "curlimages/curl:8.11.1",
				Command: []string{"sh", "-c", cmd, "probe", url},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				TerminationMessagePath:   "/dev/termination-log",
				TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			}},
		},
	}
	_ = k8s.Delete(ctx, p)
	gone := time.Now().Add(time.Minute)
	for time.Now().Before(gone) {
		var scratch corev1.Pod
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &scratch); err != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err := k8s.Create(ctx, p); err != nil {
		t.Fatalf("create settled probe: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), p) })

	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var got corev1.Pod
		if err := k8s.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &got); err == nil {
			for _, cs := range got.Status.ContainerStatuses {
				if cs.State.Terminated != nil {
					return strings.TrimSpace(cs.State.Terminated.Message)
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("the settled probe %q never completed", name)
	return ""
}
