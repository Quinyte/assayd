// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

const k3sServiceKey = "/var/lib/rancher/k3s/server/tls/service.key"

// Design 32 C7: an opted-in Agent keeps its tools when the cluster changes the
// key it signs tokens with, and a token of a key the cluster dropped is
// refused.
//
// It changes the key of a real API server, the documented way for k3s, and
// restarts the node twice. Every workload on the cluster restarts with it, so
// hack/e2e.sh runs this alone, last, and only on a cluster it may break. The
// node's restart also restarts the operator and the gateway, so the times it
// logs are for a key change on one node and not for the 60-second re-read alone;
// envtest's TestKeyChangesAndAuthorizationPoliciesReachTheAgent covers that.
func TestAnOptedInAgentSurvivesATokenKeyChange(t *testing.T) {
	node := os.Getenv("ASSAYD_E2E_KEY_ROTATION_NODE")
	if node == "" {
		t.Skip("ASSAYD_E2E_KEY_ROTATION_NODE is unset: changing the cluster's token key is NOT EXERCISED here; " +
			"hack/e2e.sh runs it after the other rows, on a disposable k3d cluster")
	}
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureNamespace(t, ctx, callerNS)
	deployMCPServer(t, ctx, gwNS, os.Getenv("ASSAYD_E2E_MCP_IMAGE"))
	clients, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	gw := fmt.Sprintf("http://%s.%s.svc.cluster.local", gatewayService(t, ctx, gwNS, gwName), gwNS)
	f := &toolCallers{gwNS: gwNS, gwName: gwName, suffix: os.Getenv("ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX"), clients: clients,
		runNS: controller.RunNamespaceName(callerNS), mcpURL: gw + ":8081/mcp", a2aURL: gw + ":8080" + a2aSendMessage}
	const name = "callerkeys"
	a := callerAgent(name, img)
	_ = k8s.Delete(ctx, a)
	waitAgentGone(t, ctx, callerNS, name)
	a = callerAgent(name, img)
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })
	workload := controller.WorkloadName(name, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, workload, 4*time.Minute)
	f.waitApplied(t, ctx, name)
	ensureAPIKeys(t, ctx)
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: "probe-keys"}})
	})
	mint := func() string {
		return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(name), f.host(name), 3600)
	}
	usesTools := func(when string) {
		t.Helper()
		ask := f.asker(t, ctx, name)
		var got toolTask
		for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
			if got = ask("echo_text", when); got.State == "TASK_STATE_COMPLETED" {
				t.Logf("%s, the Agent used its tool", when)
				return
			}
		}
		t.Errorf("%s, the Agent could not use its tool: %+v", when, got)
	}

	f.probe = startProbePod(t, ctx, "probe-keys")
	before := mint()
	f.settles(t, ctx, name, before, 200, "control: a token of the first key")
	usesTools("before the change")

	oldKey := inNode(t, node, "", "cat", k3sServiceKey)
	newKey := newServiceKey(t)

	// The new key signs, and the old one still verifies.
	changed := f.changeServiceKey(t, ctx, node, newKey+oldKey)
	f.reachesGatewayAgain(t, ctx, name, 5*time.Minute)
	waitAvailable(t, ctx, workload, 5*time.Minute)
	after := mint()
	if keyID(t, after) == keyID(t, before) {
		t.Fatal("the cluster still signs with the first key, so nothing below measures a key change")
	}
	f.settles(t, ctx, name, after, 200, "a token of the new key")
	t.Logf("a token of the new key was admitted %s after the node was restarted", time.Since(changed).Round(time.Second))
	f.answers(t, ctx, name, before, 200, "a token of the first key, which the cluster still publishes")
	f.assertPublishedKeys(t, ctx, name, keyID(t, before), keyID(t, after))
	usesTools("with the new key")

	// The old key is gone.
	changed = f.changeServiceKey(t, ctx, node, newKey)
	f.reachesGatewayAgain(t, ctx, name, 5*time.Minute)
	waitAvailable(t, ctx, workload, 5*time.Minute)
	f.settles(t, ctx, name, before, 401, "a token of the dropped key")
	t.Logf("a token of the dropped key was refused %s after the node was restarted", time.Since(changed).Round(time.Second))
	f.settles(t, ctx, name, mint(), 200, "control: a token of the key in use")
	f.assertPublishedKeys(t, ctx, name, keyID(t, after))
	usesTools("with the first key gone")
}

// changeServiceKey gives the API server on node a new service account key file,
// whose first key signs, and restarts the node. It returns when it restarted.
func (f *toolCallers) changeServiceKey(t *testing.T, ctx context.Context, node, keyFile string) time.Time {
	t.Helper()
	const dir = "/tmp/assayd-service-key"
	inNode(t, node, keyFile, "sh", "-c", "rm -rf "+dir+" && mkdir -p "+dir+"/tls && umask 077 && cat > "+dir+"/tls/service.key")
	inNode(t, node, "", "k3s", "certificate", "rotate-ca", "--path="+dir)
	inNode(t, node, "", "rm", "-rf", dir)
	restarted := time.Now()
	if out, err := exec.Command("docker", "restart", node).CombinedOutput(); err != nil {
		t.Fatalf("restart %s: %v: %s", node, err, out)
	}
	var last error
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, last = f.clients.Discovery().RESTClient().Get().AbsPath("/readyz").DoRaw(bounded)
		cancel()
		if last == nil {
			t.Logf("the API server was ready %s after the restart", time.Since(restarted).Round(time.Second))
			return restarted
		}
	}
	t.Fatalf("the API server did not come back: %v", last)
	return restarted
}

// reachesGatewayAgain waits until a new probe Pod gets any HTTP answer from
// agent's tool route, and leaves that Pod in f.probe.
//
// k3d drains a node it stops, so a restart starts every Pod again, the cluster's
// DNS server and the gateway among them. A k3s 1.33 node was also seen to crash
// and restart once more a few seconds after it answered /readyz. Until all of
// that is over a request fails for reasons that say nothing about its token, so
// those failures are kept out of the time a row gives a token to settle.
//
// A Pod that gets no answer for a minute is replaced, and the log says so: if
// only the replacement gets one, the first Pod's own network was at fault.
func (f *toolCallers) reachesGatewayAgain(t *testing.T, ctx context.Context, agent string, bound time.Duration) {
	t.Helper()
	start := time.Now()
	var last error
	for time.Since(start) < bound {
		if f.probe, last = newProbePod(ctx, "probe-keys"); last != nil {
			t.Logf("no probe Pod %s after the API server was ready: %v", time.Since(start).Round(time.Second), last)
			time.Sleep(5 * time.Second)
			continue
		}
		for tried := time.Now(); time.Since(tried) < time.Minute && time.Since(start) < bound; time.Sleep(time.Second) {
			if last = f.send(t, ctx, agent, "", "tools/list", nil).err; last == nil {
				t.Logf("a Pod reached the gateway by name %s after the API server was ready", time.Since(start).Round(time.Second))
				return
			}
		}
		t.Logf("a probe Pod got no answer from the gateway in a minute (curl's exit code 6 is a name lookup): %v\n%s", last, f.podStates(ctx))
	}
	t.Fatalf("no Pod reached the gateway in the %s after the API server was ready, so no token was tried: %v\n%s",
		time.Since(start).Round(time.Second), last, f.podStates(ctx))
}

// podStates lists the Pods a request to the gateway needs, for a failure.
func (f *toolCallers) podStates(ctx context.Context) string {
	var b strings.Builder
	for _, ns := range []string{"kube-system", f.gwNS, f.runNS, callerNS} {
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(ns)); err != nil {
			fmt.Fprintf(&b, "%s: %v\n", ns, err)
			continue
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			ready, restarts, waiting := false, int32(0), ""
			for _, c := range p.Status.Conditions {
				ready = ready || c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
			}
			for _, cs := range p.Status.ContainerStatuses {
				restarts += cs.RestartCount
				if cs.State.Waiting != nil {
					waiting += " " + cs.State.Waiting.Reason
				}
			}
			fmt.Fprintf(&b, "%s/%s: %s ready=%t restarts=%d ip=%s deleting=%t%s\n",
				ns, p.Name, p.Status.Phase, ready, restarts, p.Status.PodIP, p.DeletionTimestamp != nil, waiting)
		}
	}
	return b.String()
}

// inNode runs a command in the node's container. Its input and its output can
// be a private key, so neither is ever printed.
func inNode(t *testing.T, node, input string, command ...string) string {
	t.Helper()
	cmd := exec.Command("docker", append([]string{"exec", "-i", node}, command...)...)
	cmd.Stdin = strings.NewReader(input)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s in %s: %v: %s", command[0], node, err, stderr.String())
	}
	return stdout.String()
}

func newServiceKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// keyID is the id of the key that signed token.
func keyID(t *testing.T, token string) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(strings.SplitN(token, ".", 2)[0])
	if err != nil {
		t.Fatalf("a token's header does not decode: %v", err)
	}
	var header struct {
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(raw, &header); err != nil || header.Kid == "" {
		t.Fatalf("a token's header names no key: %v", err)
	}
	return header.Kid
}

// assertPublishedKeys requires the managed policy to hold exactly these keys.
func (f *toolCallers) assertPublishedKeys(t *testing.T, ctx context.Context, agent string, want ...string) {
	t.Helper()
	providers, _, _ := unstructured.NestedSlice(f.managed(t, ctx, agent).Object, "spec", "traffic", "jwtAuthentication", "providers")
	if len(providers) != 1 {
		t.Fatalf("the managed policy names %d token issuers", len(providers))
	}
	jwks, _, _ := unstructured.NestedString(providers[0].(map[string]any), "jwks", "inline")
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(jwks), &set); err != nil {
		t.Fatalf("the managed policy's keys do not decode: %v", err)
	}
	got := map[string]bool{}
	for _, k := range set.Keys {
		got[k.Kid] = true
	}
	ok := len(got) == len(want)
	for _, kid := range want {
		ok = ok && got[kid]
	}
	if !ok {
		t.Errorf("the managed policy holds keys %v, want %v", got, want)
	}
}
