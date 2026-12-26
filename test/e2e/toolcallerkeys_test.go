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

// Design 32 C7 and design 37 D7: an opted-in Agent keeps its tools, and can
// still call an Agent that lists it, when the cluster changes the key it signs
// tokens with. A token of a key the cluster dropped is refused at both.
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

	// Design 37 D7: the address other Agents call checks tokens with the same keys.
	const calledName = "calledkeys"
	called := calledAgentWith(calledName, img, name)
	_ = k8s.Delete(ctx, called.DeepCopy())
	waitAgentGone(t, ctx, callerNS, calledName)
	if err := k8s.Create(ctx, called); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), called) })
	calledWorkload := controller.WorkloadName(calledName, revision.MustHash(called.Spec))
	waitAvailable(t, ctx, calledWorkload, 4*time.Minute)
	f.waitCallersInForce(t, ctx, calledName)
	calledHost := f.agentsHost(calledName)
	mintCall := func() string { return f.agentToken(t, ctx, name, calledHost) }
	callBefore := mintCall()
	f.agentSettles(t, ctx, calledHost, callBefore, 200, "control: a call to another Agent with a token of the first key")

	oldKey := inNode(t, node, "", "cat", k3sServiceKey)
	newKey := newServiceKey(t)

	keepDNSHosts(t, ctx, node)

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
	waitAvailable(t, ctx, calledWorkload, 5*time.Minute)
	callAfter := mintCall()
	if keyID(t, callBefore) != keyID(t, before) || keyID(t, callAfter) != keyID(t, after) {
		t.Fatal("the tokens for the other Agent are not of the two keys, so the calls below measure no key change")
	}
	f.agentSettles(t, ctx, calledHost, callAfter, 200, "a call to another Agent with a token of the new key")
	f.agentAnswers(t, ctx, calledHost, callBefore, 200, "a call to another Agent with a token of the first key, which the cluster still publishes")
	usesTools("with the new key")

	// The old key is gone.
	changed = f.changeServiceKey(t, ctx, node, newKey)
	f.reachesGatewayAgain(t, ctx, name, 5*time.Minute)
	waitAvailable(t, ctx, workload, 5*time.Minute)
	f.settles(t, ctx, name, before, 401, "a token of the dropped key")
	t.Logf("a token of the dropped key was refused %s after the node was restarted", time.Since(changed).Round(time.Second))
	f.settles(t, ctx, name, mint(), 200, "control: a token of the key in use")
	waitAvailable(t, ctx, calledWorkload, 5*time.Minute)
	f.agentSettles(t, ctx, calledHost, callBefore, 401, "a call to another Agent with a token of the dropped key")
	f.agentSettles(t, ctx, calledHost, mintCall(), 200, "control: a call to another Agent with a token of the key in use")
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

// keepDNSHosts stops restarts of node from deleting the hosts file the cluster's
// DNS server mounts. If k3d's entry was in that file, it fails the test at its
// end when the entry is gone.
//
// k3d adds that file, the key NodeHosts, to the manifest k3s applied for its DNS
// server. When k3s starts again it puts its own manifest back, without that key,
// and applies it. The key is in k3s's record of what it applied last and not in
// what it applies now, so k3s deletes it, and adds it again only when it next
// handles a Node. That can be minutes later on an idle node. Until then a DNS
// server Pod that has not mounted the file stays in ContainerCreating, and while
// it is the only one no Pod can look up a cluster name.
//
// k3s does not apply a manifest that has a file of its name and ".skip" next to
// it. The file stays: without it k3s would apply the manifest within seconds.
func keepDNSHosts(t *testing.T, ctx context.Context, node string) {
	t.Helper()
	// k3d writes this name into NodeHosts and k3s does not, so after a deletion it
	// stays away, also when k3s has added the key again.
	const fromK3d = "host.k3d.internal"
	hosts := func() (string, error) {
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var cm corev1.ConfigMap
		err := k8s.Get(bounded, client.ObjectKey{Namespace: "kube-system", Name: "coredns"}, &cm)
		return cm.Data["NodeHosts"], err
	}
	before, err := hosts()
	if err != nil {
		t.Fatalf("read the hosts file of the cluster's DNS server: %v", err)
	}
	inNode(t, node, "", "touch", "/var/lib/rancher/k3s/server/manifests/coredns.yaml.skip")
	if !strings.Contains(before, fromK3d) {
		t.Logf("whether a restart deletes the DNS server's hosts file is NOT CHECKED: it has no %s to begin with: %q", fromK3d, before)
		return
	}
	t.Cleanup(func() {
		after, err := hosts()
		if err != nil {
			t.Logf("whether a restart deleted the DNS server's hosts file is NOT CHECKED: %v", err)
			return
		}
		if !strings.Contains(after, fromK3d) {
			t.Errorf("the hosts file of the cluster's DNS server lost the entry k3d put there, so it was deleted or replaced during this test. "+
				"k3s does that when it applies coredns.yaml again after a restart, which coredns.yaml.skip should have stopped. "+
				"Without the file the DNS server may not start for minutes.\nbefore: %q\nafter: %q", before, after)
		}
	})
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
