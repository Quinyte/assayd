// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

const (
	callerNS       = "assayd-e2e"
	callerA        = "callera"
	callerB        = "callerb"
	callerC        = "callerc"
	foreignIssuer  = "https://issuer.assayd.test"
	jwtLeeway      = 60 * time.Second // agentgateway 1.8.1's allowance past `exp`
	operatorNS     = "assayd-system"
	operatorDeploy = "assayd-agent-operator"
)

// toolCallers is the fixture the caller rows share.
type toolCallers struct {
	gwNS, gwName, suffix string
	runNS                string
	mcpURL, a2aURL       string
	probe                *probePod
	clients              kubernetes.Interface
}

// Design 32: an Agent whose binding sets `callerAuth: ServiceAccountToken` is
// the only caller its tool route admits.
//
// The rows are design 32 §5's, on the pinned gateway with the installed
// operator. Each refusal is falsified on the same route: with the operator
// stopped, the part of the policy that should cause the refusal is taken out,
// and the same request has to be admitted, or refused for another reason. A
// refusal that survived would not be the operator's.
//
// Tokens are minted by the cluster's own TokenRequest, for the ServiceAccounts
// the operator made. They go to curl on stdin and are never logged.
func TestAnOptedInAgentIsTheOnlyCallerOfItsTools(t *testing.T) {
	ctx := context.Background()
	f, img, _ := newToolCallers(t, ctx, "probe-caller")

	// Callera's own token, for its own tools. It is minted per use, so that no
	// row depends on one that another row's delay has aged.
	own := func(agent string) string {
		return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(agent), f.host(agent), 3600)
	}

	// The third Agent's route has an older token check of somebody else's, which
	// the gateway uses in place of the operator's. It has to exist before the
	// Agent does.
	other := newTokenSigner(t, "foreign-1")
	foreignCheck := f.foreignRoutePolicy(callerC, "caller-foreign-check", "", map[string]any{
		"jwtAuthentication": tokenCheck(foreignIssuer, f.host(callerC), other.jwks())})
	f.applyAsOperator(t, ctx, foreignCheck)

	for _, name := range []string{callerA, callerB, callerC} {
		a := callerAgent(name, img)
		_ = k8s.Delete(ctx, a)
	}
	workloads := map[string]string{}
	for _, name := range []string{callerA, callerB, callerC} {
		waitAgentGone(t, ctx, callerNS, name)
		a := callerAgent(name, img)
		if err := k8s.Create(ctx, a); err != nil {
			t.Fatalf("create agent %s: %v", name, err)
		}
		// Hashed as the API server returned it: its defaults are in the revision.
		workloads[name] = controller.WorkloadName(name, revision.MustHash(a.Spec))
		t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })
	}
	for _, name := range []string{callerA, callerB, callerC} {
		waitAvailable(t, ctx, workloads[name], 4*time.Minute)
		got := f.waitApplied(t, ctx, name)
		if want := "only ServiceAccount " + f.runNS + "/" + controller.ToolCallerAccountName(name) + " may call"; !strings.Contains(got.Message, want) {
			t.Errorf("%s: ToolPolicyApplied does not say who may call: %q", name, got.Message)
		}
	}
	f.settles(t, ctx, callerA, own(callerA), 200, "the Agent's own ServiceAccount is admitted to its tools")

	// Minted now and used at the end, so that the wait for it to expire is
	// spent on the other rows. Ten minutes is the shortest the API server gives.
	aging, agingExpires := f.tokenExpiring(t, ctx, f.runNS, controller.ToolCallerAccountName(callerA), f.host(callerA), 600)
	f.answers(t, ctx, callerA, aging, 200, "control: a ten-minute token works before it expires")
	// Design 37's row for the same thing, here so that both share one wait.
	called := calledAgentWith("a2aaged", img, callerA)
	createAgent(t, ctx, called)
	calledHost := f.agentsHost(called.Name)
	f.waitCallersInForce(t, ctx, called.Name)
	agingCall, agingCallExpires := f.tokenExpiring(t, ctx, f.runNS, controller.ToolCallerAccountName(callerA), calledHost, 600)
	f.agentSettles(t, ctx, calledHost, agingCall, 200, "control: a ten-minute token for another Agent works before it expires")

	// The tokens every refusal row uses.
	otherAgent := func() string { // another Agent, asking for this Agent's audience
		return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(callerB), f.host(callerA), 3600)
	}
	namesake := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: controller.ToolCallerAccountName(callerA)}}
	_ = k8s.Delete(ctx, namesake.DeepCopy())
	if err := k8s.Create(ctx, namesake.DeepCopy()); err != nil {
		t.Fatalf("create the ServiceAccount of the same name in %s: %v", callerNS, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), namesake.DeepCopy()) })
	sameName := f.token(t, ctx, callerNS, namesake.Name, f.host(callerA), 3600)
	forAPIServer := func(agent string) string {
		return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(agent), "", 3600)
	}

	ensureAPIKeys(t, ctx)

	t.Run("the Agent uses its allowed tool and no other", func(t *testing.T) {
		f.assertRunsAsItself(t, ctx, callerA)
		ask := f.asker(t, ctx, callerA)
		marker := fmt.Sprintf("caller-%d", time.Now().UnixNano())
		if got := ask("echo_text", marker); got.State != "TASK_STATE_COMPLETED" || got.Artifact != "tool echo_text: echo: "+marker {
			t.Errorf("the Agent could not use its own tool: %+v", got)
		}
		if got := ask("delete_everything", "x"); got.State != "TASK_STATE_FAILED" || !strings.Contains(got.StatusText, "unknown resource") {
			t.Errorf("a tool outside allowedTools was not refused to the admitted caller: %+v", got)
		}
		if names := f.send(t, ctx, callerA, own(callerA), "tools/list", nil).tools(); len(names) != 1 || names[0] != "echo_text" {
			t.Errorf("tools/list shows %v; want echo_text alone", names)
		}
		if line := f.serverSaw(t, ctx, marker); !strings.Contains(line, "authorization=false") {
			t.Errorf("the MCP server was sent the caller's credential: %q", line)
		}
	})

	t.Run("another workload is refused", func(t *testing.T) {
		f.answers(t, ctx, callerB, own(callerB), 200, "control: the other Agent's identity works on its own tools")
		f.answers(t, ctx, callerA, otherAgent(), 403, "another Agent holding a token for this Agent's tools")
		f.answers(t, ctx, callerA, sameName, 403, "a ServiceAccount of the same name in another namespace")
	})

	t.Run("a missing or misdirected token is refused", func(t *testing.T) {
		f.answers(t, ctx, callerA, "", 401, "no token")
		f.answers(t, ctx, callerA, own(callerB), 401, "another Agent's own token")
		f.answers(t, ctx, callerA, forAPIServer(callerA), 401, "the Agent's token for the API server")
	})

	// Cluster policies below touch the `tools` listener only, so the A2A side is
	// not under test and not affected.
	allowAll := map[string]any{"authorization": map[string]any{
		"action": "Allow", "policy": map[string]any{"matchExpressions": []any{"true"}}}}

	t.Run("a Gateway policy that allows everyone does not widen the rule", func(t *testing.T) {
		p := f.gatewayPolicy("caller-gw-allow", "", allowAll)
		f.applyAsAdmin(t, ctx, p)
		f.waitAttached(t, ctx, p)
		f.answers(t, ctx, callerA, own(callerA), 200, "beside a Gateway-level Allow, the Agent itself")
		f.answers(t, ctx, callerA, otherAgent(), 403, "beside a Gateway-level Allow, another Agent")
	})

	foreignToken := func() string {
		return other.sign(t, map[string]any{"iss": foreignIssuer, "aud": []string{f.host(callerC)},
			"sub": "system:serviceaccount:" + f.runNS + ":" + controller.ToolCallerAccountName(callerC),
			"exp": time.Now().Add(time.Hour).Unix()})
	}
	t.Run("another policy's token check cannot admit a caller", func(t *testing.T) {
		if c := f.condition(t, ctx, callerC); !strings.Contains(c.Message, f.gwNS+"/caller-foreign-check") {
			t.Errorf("ToolPolicyApplied does not name the other token check: %q", c.Message)
		}
		// 403 and not 401: the older policy's check accepted this token, so what
		// refuses it is the operator's rule.
		f.settles(t, ctx, callerC, foreignToken(), 403, "a token of another issuer naming this Agent")

		// The cluster's own issuer, checked for no audience.
		foreignCheck.Object["spec"].(map[string]any)["traffic"] = map[string]any{"jwtAuthentication": map[string]any{
			"mode": "Strict", "providers": []any{f.clusterProvider(t, ctx)}}}
		f.applyAsOperator(t, ctx, foreignCheck)
		f.settles(t, ctx, callerC, forAPIServer(callerC), 403, "this Agent's token for the API server, where no audience is checked first")
		f.answers(t, ctx, callerC, own(callerC), 200, "this Agent's token for its tools, on the same route")
	})

	t.Run("a policy that can remove the rule withdraws the route", func(t *testing.T) {
		for _, p := range []*unstructured.Unstructured{
			f.gatewayPolicy("caller-gw-override", "Override", allowAll),
			f.foreignRoutePolicy(callerA, "caller-route-override", "Override", allowAll),
		} {
			remove := f.applyAsOperator(t, ctx, p)
			c := waitForReason(t, ctx, callerA, assaydv1alpha1.CondToolPolicyApplied, controller.ReasonToolPolicyOverridden, 3*time.Minute)
			if c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, f.gwNS+"/"+p.GetName()) {
				t.Errorf("ToolPolicyApplied does not name %s: %s %q", p.GetName(), c.Status, c.Message)
			}
			// 500: a withdrawn route has no backend, and the gateway says so to a
			// caller its remaining policies admit.
			f.settles(t, ctx, callerA, own(callerA), 500, "with "+p.GetName()+", the route is withdrawn from everyone")
			remove()
			f.waitApplied(t, ctx, callerA)
			f.settles(t, ctx, callerA, own(callerA), 200, "with "+p.GetName()+" gone, the route is back")
			f.answers(t, ctx, callerA, otherAgent(), 403, "and it is checked")
		}
	})

	t.Run("each refusal is the policy's own", func(t *testing.T) {
		f.waitApplied(t, ctx, callerC) // the Gateway-level Override withdrew it too
		f.settles(t, ctx, callerC, own(callerC), 200, "control: the third Agent is served again")
		start := f.stopOperator(t, ctx)
		defer start()
		edit := func(agent, what string, change func(traffic map[string]any)) (restore func()) {
			return f.editManaged(t, ctx, agent, what, change)
		}
		provider := func(traffic map[string]any) map[string]any {
			return traffic["jwtAuthentication"].(map[string]any)["providers"].([]any)[0].(map[string]any)
		}
		rule := func(traffic map[string]any, expr string) {
			traffic["authorization"].(map[string]any)["policy"].(map[string]any)["matchExpressions"] = []any{expr}
		}

		restore := edit(callerA, "no authorization rule", func(tr map[string]any) { delete(tr, "authorization") })
		f.settles(t, ctx, callerA, otherAgent(), 200, "without the rule, another Agent is admitted")
		f.answers(t, ctx, callerA, sameName, 200, "without the rule, so is the namesake")
		restore()

		restore = edit(callerA, "no audience on the token check", func(tr map[string]any) { delete(provider(tr), "audiences") })
		// 403: the token passes the check, and the rule repeats the audience.
		f.settles(t, ctx, callerA, forAPIServer(callerA), 403, "without the audience, a token for the API server passes the token check")
		restore()

		restore = edit(callerA, "a token is optional, and no rule", func(tr map[string]any) {
			tr["jwtAuthentication"].(map[string]any)["mode"] = "Permissive"
			delete(tr, "authorization")
		})
		f.settles(t, ctx, callerA, "", 200, "with an optional token and no rule, anyone is admitted")
		restore()

		restore = edit(callerA, "the token is passed on", func(tr map[string]any) {
			tr["jwtAuthentication"].(map[string]any)["preserveToken"] = true
		})
		f.reachesServer(t, ctx, callerA, own(callerA), "authorization=true", "with preserveToken, the MCP server is sent the token")
		restore()
		f.reachesServer(t, ctx, callerA, own(callerA), "authorization=false", "without it, the MCP server is not")

		allow := f.gatewayPolicy("caller-gw-allow", "", allowAll)
		removeAllow := f.applyAsAdmin(t, ctx, allow)
		f.waitAttached(t, ctx, allow)
		restore = edit(callerA, "Allow in place of Require", func(tr map[string]any) {
			tr["authorization"].(map[string]any)["action"] = "Allow"
		})
		f.settles(t, ctx, callerA, otherAgent(), 200, "with Allow in place of Require, a Gateway-level Allow admits another Agent")
		restore()
		f.settles(t, ctx, callerA, otherAgent(), 403, "with Require back, beside the same Gateway-level Allow, another Agent")
		removeAllow()

		// callerc's token check is still the other policy's: the cluster's own
		// issuer with no audience.
		sub := "system:serviceaccount:" + f.runNS + ":" + controller.ToolCallerAccountName(callerC)
		restore = edit(callerC, "a rule without the audience", func(tr map[string]any) {
			rule(tr, fmt.Sprintf("jwt.iss == %q && jwt.sub == %q", provider(tr)["issuer"], sub))
		})
		f.settles(t, ctx, callerC, forAPIServer(callerC), 200, "without the audience in the rule, a token for the API server is admitted")
		restore()
		foreignCheck.Object["spec"].(map[string]any)["traffic"] = map[string]any{
			"jwtAuthentication": tokenCheck(foreignIssuer, f.host(callerC), other.jwks())}
		f.applyAsOperator(t, ctx, foreignCheck)
		restore = edit(callerC, "a rule without the issuer", func(tr map[string]any) {
			rule(tr, fmt.Sprintf("jwt.sub == %q && %q in jwt.aud", sub, f.host(callerC)))
		})
		f.settles(t, ctx, callerC, foreignToken(), 200, "without the issuer in the rule, another issuer's token is admitted")
		restore()

		// Why the operator withdraws the route: left published, the gateway drops
		// the operator's rule and admits another Agent.
		f.settles(t, ctx, callerA, otherAgent(), 403, "control: the restored policy refuses another Agent")
		for _, p := range []*unstructured.Unstructured{
			f.gatewayPolicy("caller-gw-override", "Override", allowAll),
			f.foreignRoutePolicy(callerA, "caller-route-override", "Override", allowAll),
		} {
			remove := f.applyAsOperator(t, ctx, p)
			f.settles(t, ctx, callerA, otherAgent(), 200, "with the operator stopped, "+p.GetName()+" admits another Agent")
			remove()
			f.settles(t, ctx, callerA, otherAgent(), 403, "with "+p.GetName()+" gone, the rule is back")
		}

		// Left for the operator to find when it starts.
		_ = edit(callerA, "an edit left behind", func(tr map[string]any) { delete(tr, "authorization") })
		f.settles(t, ctx, callerA, otherAgent(), 200, "control: the edit left behind admits another Agent")
	})

	t.Run("the operator repairs an edited check", func(t *testing.T) {
		f.settles(t, ctx, callerA, otherAgent(), 403, "with the operator back, another Agent is refused again")
		f.waitApplied(t, ctx, callerA)
		f.settles(t, ctx, callerA, own(callerA), 200, "and the Agent itself is admitted")
	})

	t.Run("an expired token is refused", func(t *testing.T) {
		if wait := time.Until(agingExpires.Add(jwtLeeway + 5*time.Second)); wait > 0 {
			t.Logf("waiting %s for a ten-minute token to expire", wait.Round(time.Second))
			time.Sleep(wait)
		}
		f.answers(t, ctx, callerA, aging, 401, "a token past its expiry and the gateway's leeway")
		f.answers(t, ctx, callerA, own(callerA), 200, "control: a fresh token of the same ServiceAccount")
		if wait := time.Until(agingCallExpires.Add(jwtLeeway + 5*time.Second)); wait > 0 {
			time.Sleep(wait)
		}
		f.agentAnswers(t, ctx, calledHost, agingCall, 401, "an expired token for another Agent")
		f.agentAnswers(t, ctx, calledHost, f.agentToken(t, ctx, callerA, calledHost), 200, "control: a fresh one")
	})
}

// newToolCallers starts the MCP server, and a probe Pod named probe. It also
// returns the images of the responder and of the MCP server.
func newToolCallers(t *testing.T, ctx context.Context, probe string) (f *toolCallers, img, mcpImg string) {
	t.Helper()
	requireCluster(t)
	requireOperator(t)
	img = responderImage(t)
	mcpImg = os.Getenv("ASSAYD_E2E_MCP_IMAGE")
	if mcpImg == "" {
		t.Fatal("ASSAYD_E2E_MCP_IMAGE is unset; `make e2e` builds the MCP server")
	}
	gwNS, gwName := requireGateway(t)
	suffix := os.Getenv("ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX")
	if suffix == "" {
		t.Fatal("ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX unset; the harness tells the chart what it is")
	}
	ensureNamespace(t, ctx, callerNS)
	deployMCPServer(t, ctx, gwNS, mcpImg)
	clients, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	gw := fmt.Sprintf("http://%s.%s.svc.cluster.local", gatewayService(t, ctx, gwNS, gwName), gwNS)
	f = &toolCallers{gwNS: gwNS, gwName: gwName, suffix: suffix, clients: clients,
		runNS: controller.RunNamespaceName(callerNS), mcpURL: gw + ":8081/mcp", a2aURL: gw + ":8080" + a2aSendMessage}
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: probe}})
	})
	f.probe = startProbePod(t, ctx, probe)
	return f, img, mcpImg
}

func callerAgent(name, img string) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: callerNS},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{Image: img, Env: []corev1.EnvVar{{Name: "AGENT_NAME", Value: name}}},
			Tools: []assaydv1alpha1.ToolBinding{{
				Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "mcp-tools"},
				AllowedTools: []string{"echo_text"}, CallerAuth: assaydv1alpha1.ToolCallerServiceAccountToken,
			}},
		},
	}
}

func (f *toolCallers) host(agent string) string {
	return controller.ToolHostname(agent, callerNS, f.suffix)
}

func (f *toolCallers) token(t *testing.T, ctx context.Context, ns, account, audience string, seconds int64) string {
	t.Helper()
	token, _ := f.tokenExpiring(t, ctx, ns, account, audience, seconds)
	return token
}

// tokenExpiring asks the API server for a token of a ServiceAccount. No
// audience means the API server's own.
func (f *toolCallers) tokenExpiring(t *testing.T, ctx context.Context, ns, account, audience string, seconds int64) (string, time.Time) {
	t.Helper()
	req := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}
	if audience != "" {
		req.Spec.Audiences = []string{audience}
	}
	got, err := f.clients.CoreV1().ServiceAccounts(ns).CreateToken(ctx, account, req, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("request a token for ServiceAccount %s/%s: %v", ns, account, err)
	}
	return got.Status.Token, got.Status.ExpirationTimestamp.Time
}

// toolAnswer is one answer of an Agent's tool route.
type toolAnswer struct {
	code int
	body string
	err  error
}

func (a toolAnswer) String() string {
	if a.err != nil {
		return "no answer: " + a.err.Error()
	}
	return fmt.Sprintf("%d %.200q", a.code, a.body)
}

func (a toolAnswer) tools() []string {
	res, _ := decodeMCPReply(a.body)["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	var names []string
	for _, item := range list {
		m, _ := item.(map[string]any)
		n, _ := m["name"].(string)
		names = append(names, n)
	}
	return names
}

// send makes one request of agent's tool route, bearing token when there is
// one. The answer of the gateway or the MCP server never carries the token.
func (f *toolCallers) send(t *testing.T, ctx context.Context, agent, token, method string, params map[string]any) toolAnswer {
	t.Helper()
	return f.sendTo(t, ctx, f.host(agent), token, method, params)
}

// sendTo is send for a tool host named in full.
func (f *toolCallers) sendTo(t *testing.T, ctx context.Context, host, token, method string, params map[string]any) toolAnswer {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	bearer, input := "", ""
	if token != "" {
		bearer, input = "-H @- ", "Authorization: Bearer "+token+"\n"
	}
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := f.probe.execWithInput(bounded, fmt.Sprintf(`curl -sS --max-time 10 %s-H 'Host: %s' -H 'Content-Type: application/json' `+
		`-H 'Accept: application/json, text/event-stream' --data '%s' -w '\n%%{http_code}' '%s'`,
		bearer, host, raw, f.mcpURL), input)
	if err != nil {
		return toolAnswer{err: err}
	}
	body, code := "", out
	if i := strings.LastIndexByte(out, '\n'); i >= 0 {
		body, code = out[:i], out[i+1:]
	}
	n, err := strconv.Atoi(code)
	return toolAnswer{code: n, body: body, err: err}
}

// answers requires one request's status. A row uses it where nothing changed
// since the route last settled.
func (f *toolCallers) answers(t *testing.T, ctx context.Context, agent, token string, want int, why string) {
	t.Helper()
	f.hostAnswers(t, ctx, f.host(agent), token, want, why)
}

func (f *toolCallers) hostAnswers(t *testing.T, ctx context.Context, host, token string, want int, why string) {
	t.Helper()
	got := f.sendTo(t, ctx, host, token, "tools/list", nil)
	if got.err != nil || got.code != want {
		t.Errorf("%s: want %d, got %s", why, want, got)
		return
	}
	t.Logf("%s: %d", why, got.code)
}

// settles waits until the gateway has read a change: five answers in a row.
func (f *toolCallers) settles(t *testing.T, ctx context.Context, agent, token string, want int, why string) {
	t.Helper()
	f.hostSettles(t, ctx, f.host(agent), token, want, why)
}

func (f *toolCallers) hostSettles(t *testing.T, ctx context.Context, host, token string, want int, why string) {
	t.Helper()
	var got toolAnswer
	run := 0
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); {
		if got = f.sendTo(t, ctx, host, token, "tools/list", nil); got.err == nil && got.code == want {
			if run++; run == 5 {
				t.Logf("%s: %d", why, got.code)
				return
			}
			continue
		}
		run = 0
		time.Sleep(time.Second)
	}
	t.Fatalf("%s: never settled on %d; last answer %s", why, want, got)
}

// serverLogged returns the first line of one MCP server's own log that carries
// marker, or "".
func (f *toolCallers) serverLogged(t *testing.T, ctx context.Context, server, marker string) string {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(f.gwNS), client.MatchingLabels{"app": server}); err != nil {
		t.Fatalf("list %s's Pods: %v", server, err)
	}
	for _, p := range pods.Items {
		raw, err := f.clients.CoreV1().Pods(f.gwNS).GetLogs(p.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
		if err != nil {
			continue // the Pod of an earlier test, going away
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, marker) {
				return line
			}
		}
	}
	return ""
}

// serverSaw returns the MCP server's own log line for the call that carried
// marker.
func (f *toolCallers) serverSaw(t *testing.T, ctx context.Context, marker string) string {
	t.Helper()
	return f.waitServerLogged(t, ctx, "mcpserver", marker)
}

func (f *toolCallers) waitServerLogged(t *testing.T, ctx context.Context, server, marker string) string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		if line := f.serverLogged(t, ctx, server, marker); line != "" {
			return line
		}
	}
	t.Fatalf("%s never logged the call %s", server, marker)
	return ""
}

// reachesServer waits until the MCP server logs want for a call of agent's.
func (f *toolCallers) reachesServer(t *testing.T, ctx context.Context, agent, token, want, why string) {
	t.Helper()
	line := ""
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		marker := fmt.Sprintf("caller-%d", time.Now().UnixNano())
		got := f.send(t, ctx, agent, token, "tools/call", map[string]any{"name": "echo_text", "arguments": map[string]any{"text": marker}})
		if got.err != nil || got.code != 200 {
			continue
		}
		if line = f.serverSaw(t, ctx, marker); strings.Contains(line, want) {
			t.Logf("%s: %s", why, want)
			return
		}
	}
	t.Fatalf("%s: want %s, last line %q", why, want, line)
}

// asker has the Agent itself call a tool, over A2A, with the token the kubelet
// gave its Pod.
func (f *toolCallers) asker(t *testing.T, ctx context.Context, agent string) func(tool, text string) toolTask {
	t.Helper()
	ask := f.bindingAsker(t, ctx, agent)
	return func(tool, text string) toolTask { return ask("", tool, text) }
}

// bindingAsker is asker for an Agent with several bindings: hostPrefix says
// which one the Agent is to use.
func (f *toolCallers) bindingAsker(t *testing.T, ctx context.Context, agent string) func(hostPrefix, tool, text string) toolTask {
	t.Helper()
	assertRouteAccepted(t, ctx, waitForPublishedRoute(t, ctx, agent, 3*time.Minute), "")
	host := emittedHostname(t, agent, callerNS)
	askThroughGateway(t, ctx, agent+"-key", f.a2aURL, host, sendMessage("key check"))
	n := 0
	return func(hostPrefix, tool, text string) toolTask {
		n++
		body := fmt.Sprintf(`{"message":{"messageId":"e2e-%d","role":"ROLE_USER","parts":[{"text":%q}],"metadata":{"tool":%q,"hostPrefix":%q}}}`,
			time.Now().UnixNano(), text, tool, hostPrefix)
		return parseToolTask(t, httpInClusterHostKey(t, ctx, fmt.Sprintf("%s-tool-%d", agent, n), f.a2aURL, host, permittedKey, body))
	}
}

// assertRunsAsItself reads the Agent's Pod: its own ServiceAccount, no role
// bound by the operator, and a non-root container whose user comes from the
// image. The last is why the token file's mode matters: the kubelet hands a
// projected token to a container's user only where the Pod names one.
func (f *toolCallers) assertRunsAsItself(t *testing.T, ctx context.Context, agent string) {
	t.Helper()
	var pods corev1.PodList
	if err := k8s.List(ctx, &pods, client.InNamespace(f.runNS), client.MatchingLabels{controller.LabelAgent: agent}); err != nil || len(pods.Items) == 0 {
		t.Fatalf("list %s's Pods: %v (%d)", agent, err, len(pods.Items))
	}
	spec := pods.Items[0].Spec
	if want := controller.ToolCallerAccountName(agent); spec.ServiceAccountName != want {
		t.Errorf("%s runs as ServiceAccount %q, not %q", agent, spec.ServiceAccountName, want)
	}
	if psc := spec.SecurityContext; psc != nil && (psc.RunAsUser != nil || psc.FSGroup != nil) {
		t.Errorf("the Pod names a user or group, so this does not measure an image's own user: %+v", psc)
	}
	if csc := spec.Containers[0].SecurityContext; csc == nil || csc.RunAsUser != nil || csc.RunAsNonRoot == nil || !*csc.RunAsNonRoot {
		if spec.SecurityContext == nil || spec.SecurityContext.RunAsNonRoot == nil || !*spec.SecurityContext.RunAsNonRoot || (csc != nil && csc.RunAsUser != nil) {
			t.Errorf("the container is not a non-root one with its image's user: %+v / %+v", csc, spec.SecurityContext)
		}
	}
}

func (f *toolCallers) condition(t *testing.T, ctx context.Context, agent string) metav1.Condition {
	t.Helper()
	var a assaydv1alpha1.Agent
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: callerNS, Name: agent}, &a); err != nil {
		t.Fatalf("read Agent %s: %v", agent, err)
	}
	for _, c := range a.Status.Conditions {
		if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) {
			return c
		}
	}
	return metav1.Condition{}
}

func (f *toolCallers) waitApplied(t *testing.T, ctx context.Context, agent string) metav1.Condition {
	t.Helper()
	return waitForReason(t, ctx, agent, assaydv1alpha1.CondToolPolicyApplied, controller.ReasonToolBindingComplete, 4*time.Minute)
}

// tokenCheck is a jwtAuthentication naming one issuer.
func tokenCheck(issuer, audience, jwks string) map[string]any {
	return map[string]any{"mode": "Strict", "providers": []any{map[string]any{
		"issuer": issuer, "audiences": []any{audience}, "jwks": map[string]any{"inline": jwks}}}}
}

// clusterProvider is the cluster's issuer and keys as the operator published
// them, with no audience.
func (f *toolCallers) clusterProvider(t *testing.T, ctx context.Context) map[string]any {
	t.Helper()
	p := f.managed(t, ctx, callerA)
	providers, _, err := unstructured.NestedSlice(p.Object, "spec", "traffic", "jwtAuthentication", "providers")
	if err != nil || len(providers) != 1 {
		t.Fatalf("the managed policy names %d token issuers: %v", len(providers), err)
	}
	provider := providers[0].(map[string]any)
	delete(provider, "audiences")
	return provider
}

func gatewayPolicyObject(ns, name string) *unstructured.Unstructured {
	p := &unstructured.Unstructured{}
	p.SetAPIVersion("agentgateway.dev/v1alpha1")
	p.SetKind("AgentgatewayPolicy")
	p.SetNamespace(ns)
	p.SetName(name)
	return p
}

func (f *toolCallers) foreignPolicy(name, inheritance string, target, traffic map[string]any) *unstructured.Unstructured {
	p := gatewayPolicyObject(f.gwNS, name)
	spec := map[string]any{"targetRefs": []any{target}, "traffic": traffic}
	if inheritance != "" {
		spec["strategy"] = map[string]any{"inheritance": inheritance}
	}
	p.Object["spec"] = spec
	return p.DeepCopy()
}

// gatewayPolicy targets the assayd Gateway's `tools` listener.
func (f *toolCallers) gatewayPolicy(name, inheritance string, traffic map[string]any) *unstructured.Unstructured {
	return f.foreignPolicy(name, inheritance, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
		"name": f.gwName, "sectionName": "tools"}, traffic)
}

// foreignRoutePolicy targets agent's managed tool route. The chart's admission
// policy lets only the operator's identity write one, so these rows act as it:
// they measure what the check does where that admission policy is absent.
func (f *toolCallers) foreignRoutePolicy(agent, name, inheritance string, traffic map[string]any) *unstructured.Unstructured {
	return f.foreignPolicy(name, inheritance, map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute",
		"name": controller.ToolManagedName(agent, callerNS)}, traffic)
}

func (f *toolCallers) applyAsOperator(t *testing.T, ctx context.Context, p *unstructured.Unstructured) (remove func()) {
	t.Helper()
	return applyPolicy(t, ctx, operatorClient(t), p)
}

func (f *toolCallers) applyAsAdmin(t *testing.T, ctx context.Context, p *unstructured.Unstructured) (remove func()) {
	t.Helper()
	return applyPolicy(t, ctx, k8s, p)
}

// applyPolicy creates p, or replaces its spec and so keeps its age.
func applyPolicy(t *testing.T, ctx context.Context, as client.Client, p *unstructured.Unstructured) (remove func()) {
	t.Helper()
	created := false
	live := gatewayPolicyObject(p.GetNamespace(), p.GetName())
	err := as.Get(ctx, client.ObjectKeyFromObject(p), live)
	if err == nil {
		err = updatePolicy(ctx, as, live, func(live *unstructured.Unstructured) {
			live.Object["spec"] = p.DeepCopy().Object["spec"]
		})
	} else if client.IgnoreNotFound(err) == nil {
		created = true
		err = as.Create(ctx, p.DeepCopy())
	}
	if err != nil {
		t.Fatalf("write AgentgatewayPolicy %s: %v", p.GetName(), err)
	}
	remove = func() { _ = as.Delete(context.Background(), gatewayPolicyObject(p.GetNamespace(), p.GetName())) }
	if created { // an update leaves the cleanup to the test that created it
		t.Cleanup(remove)
	}
	return remove
}

// updatePolicy changes a policy as it now stands. The gateway writes status on
// the same object, so an update can lose to it and is then made again.
func updatePolicy(ctx context.Context, as client.Client, p *unstructured.Unstructured, change func(live *unstructured.Unstructured)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live := gatewayPolicyObject(p.GetNamespace(), p.GetName())
		if err := as.Get(ctx, client.ObjectKeyFromObject(p), live); err != nil {
			return err
		}
		change(live)
		return as.Update(ctx, live)
	})
}

// waitAttached waits for the gateway to report a policy attached, for a row
// whose expected answers are the ones it had before.
func (f *toolCallers) waitAttached(t *testing.T, ctx context.Context, p *unstructured.Unstructured) {
	t.Helper()
	assertPolicyAttached(t, ctx, p)
	time.Sleep(3 * time.Second)
}

func (f *toolCallers) managed(t *testing.T, ctx context.Context, agent string) *unstructured.Unstructured {
	t.Helper()
	p := gatewayPolicyObject(f.gwNS, controller.ToolManagedName(agent, callerNS))
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), p); err != nil {
		t.Fatalf("read %s's tool policy: %v", agent, err)
	}
	return p
}

// editManaged changes agent's managed policy under spec.traffic, and returns
// what puts it back.
func (f *toolCallers) editManaged(t *testing.T, ctx context.Context, agent, what string, change func(traffic map[string]any)) (restore func()) {
	t.Helper()
	return f.editPolicy(t, ctx, f.managed(t, ctx, agent), what, change)
}

// editPolicy is editManaged for a policy as it was read. Restoring puts back
// that read's spec.
func (f *toolCallers) editPolicy(t *testing.T, ctx context.Context, p *unstructured.Unstructured, what string, change func(traffic map[string]any)) (restore func()) {
	t.Helper()
	as := operatorClient(t)
	if err := updatePolicy(ctx, as, p, func(live *unstructured.Unstructured) {
		change(live.Object["spec"].(map[string]any)["traffic"].(map[string]any))
	}); err != nil {
		t.Fatalf("edit policy %s/%s (%s): %v", p.GetNamespace(), p.GetName(), what, err)
	}
	return func() {
		t.Helper()
		if err := updatePolicy(ctx, as, p, func(live *unstructured.Unstructured) {
			live.Object["spec"] = p.DeepCopy().Object["spec"]
		}); err != nil {
			t.Fatalf("restore policy %s/%s after %q: %v", p.GetNamespace(), p.GetName(), what, err)
		}
	}
}

// stopOperator scales the operator to nothing, so that an edit of a managed
// policy stays. The returned function starts it again and waits for it.
func (f *toolCallers) stopOperator(t *testing.T, ctx context.Context) (start func()) {
	t.Helper()
	return f.stopDeployment(t, ctx, client.ObjectKey{Namespace: operatorNS, Name: operatorDeploy})
}

// stopDeployment is stopOperator for any Deployment.
func (f *toolCallers) stopDeployment(t *testing.T, ctx context.Context, key client.ObjectKey) (start func()) {
	t.Helper()
	var d appsv1.Deployment
	if err := k8s.Get(ctx, key, &d); err != nil {
		t.Fatalf("read Deployment %s: %v", key, err)
	}
	was := ptr(int32(1))
	if d.Spec.Replicas != nil && *d.Spec.Replicas > 0 {
		was = ptr(*d.Spec.Replicas)
	}
	scale := func(ctx context.Context, n int32) error {
		var live appsv1.Deployment
		if err := k8s.Get(ctx, key, &live); err != nil {
			return err
		}
		before := live.DeepCopy()
		live.Spec.Replicas = &n
		return k8s.Patch(ctx, &live, client.MergeFrom(before))
	}
	started := false
	start = func() {
		if started {
			return
		}
		started = true
		background := context.Background()
		if err := scale(background, *was); err != nil {
			t.Errorf("start %s again: %v", key, err)
			return
		}
		for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			var live appsv1.Deployment
			if err := k8s.Get(background, key, &live); err == nil && live.Status.ObservedGeneration == live.Generation &&
				live.Status.AvailableReplicas >= *was {
				return
			}
		}
		t.Errorf("%s did not become available again", key)
	}
	t.Cleanup(start)
	if err := scale(ctx, 0); err != nil {
		t.Fatalf("stop %s: %v", key, err)
	}
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		var pods corev1.PodList
		if err := k8s.List(ctx, &pods, client.InNamespace(key.Namespace), client.MatchingLabels(d.Spec.Selector.MatchLabels)); err == nil && len(pods.Items) == 0 {
			return start
		}
	}
	t.Fatalf("the Pods of %s never went away", key)
	return start
}

// tokenSigner is an issuer this test owns.
type tokenSigner struct {
	kid string
	key *rsa.PrivateKey
}

func newTokenSigner(t *testing.T, kid string) tokenSigner {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return tokenSigner{kid: kid, key: key}
}

func (s tokenSigner) jwks() string {
	b64 := base64.RawURLEncoding.EncodeToString
	out, _ := json.Marshal(map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig",
		"kid": s.kid, "n": b64(s.key.N.Bytes()), "e": b64(big.NewInt(int64(s.key.E)).Bytes())}}})
	return string(out)
}

func (s tokenSigner) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": s.kid})
	body, _ := json.Marshal(claims)
	signed := b64(header) + "." + b64(body)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + b64(sig)
}
