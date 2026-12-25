// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 30's native tool policy: the operator emits HTTPRoute and AgentgatewayPolicy
// objects from `spec.tools`, enforcing an allowlist and rate limit on tool calls.
//
// This test uses the harness-created Backend (mcp-tools in the Gateway namespace,
// labelled with the attestation token) and creates an Agent with spec.tools to
// trigger the operator-emitted policy. It then verifies:
// - ToolPolicyApplied=True after the policy converges
// - tools/list shows only the allowed tools
// - tools/call on denied tool is refused with -32602
// - tools/call on allowed tool succeeds
// - 6th call within the minute is throttled (HTTP 200, result.isError: true)
// - the same list, refusal and throttle hold for a 2026-07-28 client
// - A2A through the serving route still answers
func TestOperatorEmittedToolPolicyWithSpecTools(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	mcpImg := os.Getenv("ASSAYD_E2E_MCP_IMAGE")
	if mcpImg == "" {
		t.Fatal("ASSAYD_E2E_MCP_IMAGE is unset; `make e2e` builds the MCP server")
	}
	gwNS, gwName := requireGateway(t)
	gwURL := os.Getenv("ASSAYD_E2E_GATEWAY_URL")
	hostSuffix := os.Getenv("ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX")
	if gwURL == "" || hostSuffix == "" {
		t.Fatal("ASSAYD_E2E_GATEWAY_URL or ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX unset; the harness " +
			"creates the Gateway and tells the chart where agents' egress goes")
	}
	ctx := context.Background()
	ensureNamespace(t, ctx, "assayd-e2e")

	// The harness deploys the MCP server and creates the Backend in GATEWAY_NS.
	// Deploy the MCP server if not already deployed.
	deployMCPServer(t, ctx, gwNS, mcpImg)

	// The harness creates the Backend with the attestation token.
	// Wait for it to exist.
	backendName := "mcp-tools"
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var b unstructured.Unstructured
		b.SetAPIVersion("agentgateway.dev/v1alpha1")
		b.SetKind("AgentgatewayBackend")
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: gwNS, Name: backendName}, &b); err == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}

	// Create an Agent with spec.tools to trigger the operator-emitted policy.
	const name = "toolpolicy"
	rateLimit := int32(5)
	a := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{
				Image: img,
				Env: []corev1.EnvVar{
					{Name: "AGENT_NAME", Value: name},
				},
			},
			Tools: []assaydv1alpha1.ToolBinding{{
				Name:               "mcp",
				BackendRef:         &assaydv1alpha1.ToolBackendRef{Name: backendName},
				AllowedTools:       []string{"echo_text"},
				RateLimitPerMinute: &rateLimit,
			}},
		},
	}

	// Clean up any previous run's Agent.
	_ = k8s.Delete(ctx, a)
	waitAgentGone(t, ctx, "assayd-e2e", name)
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })

	// Wait for the workload to be available.
	wl := controller.WorkloadName(name, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, wl, 4*time.Minute)

	// Wait for ToolPolicyApplied=True.
	t.Log("waiting for ToolPolicyApplied=True")
	deadline = time.Now().Add(3 * time.Minute)
	var gotAgent assaydv1alpha1.Agent
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "assayd-e2e", Name: name}, &gotAgent); err == nil {
			for _, c := range gotAgent.Status.Conditions {
				if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) && c.Status == metav1.ConditionTrue {
					t.Logf("ToolPolicyApplied=True: %s", c.Reason)
					goto policyApplied
				}
			}
		}
		time.Sleep(5 * time.Second)
	}
	// Did not reach policyApplied
	for _, c := range gotAgent.Status.Conditions {
		if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) {
			t.Fatalf("ToolPolicyApplied never became True: status=%s reason=%s message=%s",
				c.Status, c.Reason, c.Message)
		}
	}
	t.Fatal("ToolPolicyApplied condition never appeared")
policyApplied:

	// The tool host is <agent>.<namespace>.tools.<suffix>.
	toolHost := controller.ToolHostname(name, "assayd-e2e", hostSuffix)
	t.Logf("tool host: %s", toolHost)

	// Make MCP calls through the gateway to the tool route.
	gwSvc := gatewayService(t, ctx, gwNS, gwName)
	mcpURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8081/mcp", gwSvc, gwNS)

	// Reserve a separate source IP before the other probes start. All six
	// limiter calls must share a source, and the allowlist checks must not
	// spend any of that source's allowance.
	const rateProbe = "probe-tool-rate"
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "assayd-e2e", Name: rateProbe}})
	})
	probe := startProbePod(t, ctx, rateProbe)

	// Two more sources for the 2026-07-28 client: one for its own burst, one for
	// everything else it sends.
	const modernRateProbe, modernProbe = "probe-tool-modern-rate", "probe-tool-modern"
	t.Cleanup(func() {
		for _, n := range []string{modernRateProbe, modernProbe} {
			_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "assayd-e2e", Name: n}})
		}
	})
	modernLimited, modernOther := startProbePod(t, ctx, modernRateProbe), startProbePod(t, ctx, modernProbe)

	// Initialize the MCP session.
	var initRes map[string]any
	deadline = time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		initRes = mcpCall(t, ctx, "mcp-init", mcpURL, toolHost, 1, "initialize", map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "assayd-e2e", "version": "0"},
		})
		if initRes["result"] != nil {
			break
		}
		time.Sleep(5 * time.Second)
	}
	res, _ := initRes["result"].(map[string]any)
	if res == nil {
		t.Fatalf("initialize never succeeded through the gateway: %+v", initRes)
	}

	// tools/list should show only echo_text (the allowed tool).
	names := toolNames(t, ctx, "mcp-list-filtered", mcpURL, toolHost)
	if names["delete_everything"] {
		t.Errorf("tools/list shows delete_everything, which is not in allowedTools: %v", names)
	}
	if !names["echo_text"] {
		t.Errorf("tools/list does not show echo_text, which is in allowedTools: %v", names)
	}

	// tools/call echo_text should succeed.
	out := mcpCall(t, ctx, "mcp-call-allowed", mcpURL, toolHost, 2, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "policy test"},
	})
	if got := mcpText(t, out); got != "echo: policy test" {
		t.Errorf("echo_text did not return expected result: %q (%+v)", got, out)
	}

	// tools/call delete_everything should be refused with -32602.
	out = mcpCall(t, ctx, "mcp-call-refused", mcpURL, toolHost, 3, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "x"},
	})
	rpcErr, _ := out["error"].(map[string]any)
	if rpcErr == nil {
		t.Fatalf("delete_everything was called; the allowlist should have refused it: %+v", out)
	}
	errCode, _ := rpcErr["code"].(float64)
	if int(errCode) != -32602 {
		t.Errorf("delete_everything refusal code is %v, want -32602", errCode)
	}
	msg, _ := rpcErr["message"].(string)
	if !strings.Contains(msg, "unknown resource") {
		t.Errorf("delete_everything refusal message is %q, want 'unknown resource'", msg)
	}

	// Rate limit test: five successes followed by the measured MCP throttle
	// response. Bound the entire burst below the limiter's minute window.
	burst, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for i := 1; i <= 6; i++ {
		message := fmt.Sprintf("call %d", i)
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": i, "method": "tools/call", "params": map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": message},
		}})
		if err != nil {
			t.Fatal(err)
		}
		reply, err := probe.exec(burst, fmt.Sprintf(
			`curl -sS --max-time 5 -H 'Host: %s' -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' --data '%s' -w '\n%%{http_code}' '%s'`,
			toolHost, raw, mcpURL))
		if err != nil {
			t.Fatalf("limiter call %d: %v", i, err)
		}
		sep := strings.LastIndexByte(reply, '\n')
		if sep < 0 || reply[sep+1:] != "200" {
			t.Fatalf("limiter call %d: expected HTTP 200, got %q", i, reply)
		}
		out := decodeMCPReply(reply[:sep])
		result, _ := out["result"].(map[string]any)
		isError, _ := result["isError"].(bool)
		if i < 6 {
			if text := mcpText(t, out); isError || text != "echo: "+message {
				t.Fatalf("limiter call %d should succeed: %+v", i, out)
			}
		} else if !isError || !strings.Contains(mcpText(t, out), "rate limit exceeded") {
			t.Fatalf("sixth call must return the MCP throttle response: %+v", out)
		}
	}

	// The same policy, for a client on MCP 2026-07-28 (design 30 A2).
	assertModernToolPolicy(t, ctx, modernLimited.exec, modernOther.exec, mcpURL, toolHost)

	// A2A through the serving route should still work.
	assertRouteAccepted(t, ctx, waitForPublishedRoute(t, ctx, name, 3*time.Minute), wl)
	ensureAPIKeys(t, ctx)
	a2aURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gwSvc, gwNS) + a2aSendMessage
	a2aHost := emittedHostname(t, name, "assayd-e2e")
	askThroughGateway(t, ctx, "a2a-serving", a2aURL, a2aHost, sendMessage("A2A still works"))
}

// MCP tool calls via hand-authored route: the toolRouteWriters positive control.
//
// This test verifies that the chart's admission.toolRouteWriters identity can
// still author routes on the `tools` listener (design 07 A6.15). It does NOT
// use spec.tools or operator-emitted policy; it uses the harness-created
// Backend and a hand-authored route.
func TestMCPToolRouteWritersPositiveControl(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := os.Getenv("ASSAYD_E2E_MCP_IMAGE")
	if img == "" {
		if reason := os.Getenv("ASSAYD_E2E_RESPONDER_SKIP"); reason != "" {
			t.Skip("MCP tool call NOT EXERCISED: " + reason)
		}
		t.Fatal("ASSAYD_E2E_MCP_IMAGE is unset; `make e2e` builds the MCP server and pushes " +
			"it to the suite's registry")
	}
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()

	// The harness deploys the MCP server in the Gateway namespace.
	deployMCPServer(t, ctx, gwNS, img)

	// Attach a route as the toolRouteWriters identity.
	route := attachMCPRoute(t, ctx, gwNS, gwNS, gwName)
	assertRouteAccepted(t, ctx, route, "mcp-tools")

	gwSvc := gatewayService(t, ctx, gwNS, gwName)
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8081/mcp", gwSvc, gwNS)
	const mcpHost = "mcp.assayd.test"

	// Initialize and verify the MCP server is reachable.
	var initRes map[string]any
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		initRes = mcpCall(t, ctx, "mcp-init", url, mcpHost, 1, "initialize", map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "assayd-e2e", "version": "0"},
		})
		if initRes["result"] != nil {
			break
		}
		time.Sleep(5 * time.Second)
	}
	res, _ := initRes["result"].(map[string]any)
	if res == nil {
		t.Fatalf("initialize never succeeded through the gateway: %+v", initRes)
	}

	// Without any policy, both tools should be visible.
	names := toolNames(t, ctx, "mcp-list", url, mcpHost)
	if !names["echo_text"] || !names["delete_everything"] {
		t.Fatalf("without policy the gateway should list both tools: %v", names)
	}

	// A tool call should succeed.
	out := mcpCall(t, ctx, "mcp-call", url, mcpHost, 2, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "hand-authored route"},
	})
	if got := mcpText(t, out); got != "echo: hand-authored route" {
		t.Fatalf("the MCP tool call did not return the tool's answer: %q (%+v)", got, out)
	}

	// The control for assertModernToolPolicy: with no policy, a 2026-07-28 client
	// lists both tools and calls the one the policy refuses.
	const modernControl = "probe-tool-modern-control"
	t.Cleanup(func() {
		_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "assayd-e2e", Name: modernControl}})
	})
	ensureNamespace(t, ctx, "assayd-e2e")
	assertModernWithoutPolicy(t, ctx, startProbePod(t, ctx, modernControl).exec, url, mcpHost)
}

// ADR-0030's clause WITH its subject: "one **agent** completes one A2A task and
// one MCP tool call through the gateway." Design 30 replaces hand-authored
// allowlist policies with operator-emitted ones via spec.tools.
//
// The agent asks for a task over A2A, through the operator's route, and
// completes it BY calling a tool over MCP — through the gateway at
// ASSAYD_GATEWAY_URL with Host=ASSAYD_TOOL_HOST. The operator emits both the
// tool route and the AgentgatewayPolicy from spec.tools.
func TestAnAgentCompletesATaskByCallingAToolThroughTheGateway(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	mcpImg := os.Getenv("ASSAYD_E2E_MCP_IMAGE")
	if mcpImg == "" {
		t.Fatal("ASSAYD_E2E_MCP_IMAGE is unset; `make e2e` builds the MCP server")
	}
	gwNS, gwName := requireGateway(t)
	gwURL := os.Getenv("ASSAYD_E2E_GATEWAY_URL")
	hostSuffix := os.Getenv("ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX")
	if gwURL == "" || hostSuffix == "" {
		t.Fatal("ASSAYD_E2E_GATEWAY_URL or ASSAYD_E2E_GATEWAY_HOSTNAME_SUFFIX unset; the harness " +
			"creates the Gateway and tells the chart where agents' egress goes")
	}
	ctx := context.Background()
	ensureNamespace(t, ctx, "assayd-e2e")

	// The harness deploys the MCP server and creates the Backend in GATEWAY_NS.
	deployMCPServer(t, ctx, gwNS, mcpImg)

	// Wait for the harness-created Backend to exist.
	backendName := "mcp-tools"
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		var b unstructured.Unstructured
		b.SetAPIVersion("agentgateway.dev/v1alpha1")
		b.SetKind("AgentgatewayBackend")
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: gwNS, Name: backendName}, &b); err == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}

	// Create an Agent WITH spec.tools to trigger the operator-emitted policy.
	// The operator injects ASSAYD_TOOL_HOST, which the responder uses as the Host
	// header for MCP calls.
	const name = "toolcaller"
	rateLimit := int32(5)
	a := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "assayd-e2e"},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{
				Image: img,
				Env: []corev1.EnvVar{
					{Name: "AGENT_NAME", Value: name},
					// ASSAYD_TOOL_HOST is injected by the operator from spec.tools.
					// The responder uses it as the Host header for MCP calls.
				},
			},
			Tools: []assaydv1alpha1.ToolBinding{{
				Name:               "mcp",
				BackendRef:         &assaydv1alpha1.ToolBackendRef{Name: backendName},
				AllowedTools:       []string{"echo_text"},
				RateLimitPerMinute: &rateLimit,
			}},
		},
	}

	// Clean up any previous run's Agent.
	_ = k8s.Delete(ctx, a)
	waitAgentGone(t, ctx, "assayd-e2e", name)
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })

	wl := controller.WorkloadName(name, revision.MustHash(a.Spec))
	waitAvailable(t, ctx, wl, 4*time.Minute)

	// Wait for ToolPolicyApplied=True.
	t.Log("waiting for ToolPolicyApplied=True")
	deadline = time.Now().Add(3 * time.Minute)
	var gotAgent assaydv1alpha1.Agent
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: "assayd-e2e", Name: name}, &gotAgent); err == nil {
			for _, c := range gotAgent.Status.Conditions {
				if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) && c.Status == metav1.ConditionTrue {
					t.Logf("ToolPolicyApplied=True: %s", c.Reason)
					goto policyApplied
				}
			}
		}
		time.Sleep(5 * time.Second)
	}
	for _, c := range gotAgent.Status.Conditions {
		if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) {
			t.Fatalf("ToolPolicyApplied never became True: status=%s reason=%s message=%s",
				c.Status, c.Reason, c.Message)
		}
	}
	t.Fatal("ToolPolicyApplied condition never appeared")
policyApplied:

	assertRouteAccepted(t, ctx, waitForPublishedRoute(t, ctx, name, 3*time.Minute), wl)
	ensureAPIKeys(t, ctx)

	// Verify the operator's injection of ASSAYD_GATEWAY_URL and ASSAYD_TOOL_HOST.
	var dep appsv1.Deployment
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: controller.RunNamespaceName("assayd-e2e"), Name: wl},
		&dep); err != nil {
		t.Fatalf("read the agent's workload: %v", err)
	}
	injectedGW, injectedHost := "", ""
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == controller.EnvGatewayURL {
				injectedGW = e.Value
			}
			if e.Name == controller.EnvToolHost {
				injectedHost = e.Value
			}
		}
	}
	if injectedGW != gwURL {
		t.Fatalf("the operator rendered %s=%q into the agent's workload; the chart was given %q. "+
			"Without it the agent has no address for tools at all", controller.EnvGatewayURL, injectedGW, gwURL)
	}
	wantToolHost := controller.ToolHostname(name, "assayd-e2e", hostSuffix)
	if injectedHost != wantToolHost {
		t.Fatalf("the operator rendered %s=%q into the agent's workload; want %q (from spec.tools). "+
			"Without it the agent calls the wrong host", controller.EnvToolHost, injectedHost, wantToolHost)
	}

	// A2A serving route.
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gatewayService(t, ctx, gwNS, gwName), gwNS) +
		a2aSendMessage
	host := emittedHostname(t, name, "assayd-e2e")
	askThroughGateway(t, ctx, "toolkey", url, host, sendMessage("key check"))
	ask := func(tag, tool, text string) toolTask {
		body := fmt.Sprintf(`{"message":{"messageId":"e2e-%d","role":"ROLE_USER","parts":[{"text":%q}],`+
			`"metadata":{"tool":%q}}}`, time.Now().UnixNano(), text, tool)
		return parseToolTask(t, httpInClusterHostKey(t, ctx, tag, url, host, permittedKey, body))
	}

	// The MCP backend answers 503 until it resolves a target, and the agent
	// reports that as a FAILED task — so the first completion is waited for.
	var got toolTask
	deadline = time.Now().Add(2 * time.Minute)
	for i := 0; time.Now().Before(deadline); i++ {
		if got = ask(fmt.Sprintf("tool-%d", i), "echo_text", "from the agent"); got.State == "TASK_STATE_COMPLETED" {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if got.State != "TASK_STATE_COMPLETED" {
		t.Fatalf("the agent never completed a task by calling a tool through the gateway: %+v", got)
	}
	if got.Artifact != "tool echo_text: echo: from the agent" {
		t.Errorf("the task's artifact is %q, not the tool's answer relayed by the agent", got.Artifact)
	}
	if got.Agent != name {
		t.Errorf("the task was completed by %q, not %q", got.Agent, name)
	}
	if got.Gateway != gwURL {
		t.Errorf("the agent reports ASSAYD_GATEWAY_URL=%q; the chart was given %q, so the operator's "+
			"injection did not reach it", got.Gateway, gwURL)
	}

	// The refusal: spec.tools.allowedTools is [echo_text], so delete_everything
	// must be refused. agentgateway 1.8.1 returns "unknown resource" (no tool name)
	// for a denied MCP tool call due to 1.7.0's error redaction.
	refusalPredicate := func(r toolTask) bool {
		return r.State == "TASK_STATE_FAILED" && strings.Contains(r.StatusText, "unknown resource")
	}
	got = ask("tool-refused", "delete_everything", "x")
	if !refusalPredicate(got) {
		t.Errorf("under spec.tools.allowedTools=[echo_text] the agent's delete_everything task is %+v; "+
			"want TASK_STATE_FAILED carrying the gateway's `unknown resource` refusal (1.8.1 error redaction)", got)
	}

	// The allowed tool still works.
	if got = ask("tool-allowed", "echo_text", "still allowed"); got.State != "TASK_STATE_COMPLETED" ||
		got.Artifact != "tool echo_text: echo: still allowed" {
		t.Errorf("the allowed tool stopped working under the allowlist: %+v", got)
	}
}

// waitAgentGone waits until an Agent is deleted and no workload of it remains in
// its run namespace, so a test that recreates it measures a fresh revision.
func waitAgentGone(t *testing.T, ctx context.Context, ns, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var a assaydv1alpha1.Agent
		agentGone := apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &a))
		var deps appsv1.DeploymentList
		_ = k8s.List(ctx, &deps, client.InNamespace(controller.RunNamespaceName(ns)),
			client.MatchingLabels{controller.LabelAgent: name})
		if agentGone && len(deps.Items) == 0 {
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("a previous Agent %s/%s or its workload never went away", ns, name)
}

// toolTask is what a SendMessageResponse says about a call_tool task.
type toolTask struct {
	State, Artifact, StatusText, Agent, Gateway string
}

func parseToolTask(t *testing.T, body string) toolTask {
	t.Helper()
	var out struct {
		Task *struct {
			Status struct {
				State   string
				Message *struct{ Parts []struct{ Text string } }
			}
			Artifacts []struct{ Parts []struct{ Text string } }
			Metadata  map[string]string
		}
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Task == nil {
		t.Fatalf("the answer is not a SendMessageResponse carrying a task: %v\n%s", err, body)
	}
	tt := toolTask{State: out.Task.Status.State, Agent: out.Task.Metadata["agent"],
		Gateway: out.Task.Metadata["gateway"]}
	if len(out.Task.Artifacts) > 0 && len(out.Task.Artifacts[0].Parts) > 0 {
		tt.Artifact = out.Task.Artifacts[0].Parts[0].Text
	}
	if m := out.Task.Status.Message; m != nil && len(m.Parts) > 0 {
		tt.StatusText = m.Parts[0].Text
	}
	return tt
}

func deployMCPServer(t *testing.T, ctx context.Context, ns, img string) {
	t.Helper()
	deployMCPServerAs(t, ctx, ns, "mcpserver", img)
}

// deployMCPServerAs runs one MCP server behind a Service of that name.
func deployMCPServerAs(t *testing.T, ctx context.Context, ns, name, img string) {
	t.Helper()
	labels := map[string]string{"app": name}
	one := int32(1)
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "mcpserver",
					Image: img,
					Ports: []corev1.ContainerPort{{ContainerPort: 8080}},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/healthz", Port: intstr.FromInt32(8080)},
					}},
				}}},
			},
		},
	}
	_ = k8s.Delete(ctx, d)
	if err := k8s.Create(ctx, d); err != nil {
		t.Fatalf("deploy the MCP server: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), d) })

	// appProtocol is REQUIRED and is not documented on the CRD. Without
	// `agentgateway.dev/mcp` the AgentgatewayBackend reaches Accepted=True, its
	// route resolves, and every request gets 503 `mcp: no backends configured` —
	// a healthy-looking backend with no targets. This line is the whole fix.
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{{
				Port:        8080,
				TargetPort:  intstr.FromInt32(8080),
				Protocol:    corev1.ProtocolTCP,
				AppProtocol: ptr("agentgateway.dev/mcp"),
			}},
		},
	}
	_ = k8s.Delete(ctx, svc)
	if err := k8s.Create(ctx, svc); err != nil {
		t.Fatalf("expose the MCP server: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), svc) })

	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var got appsv1.Deployment
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(d), &got); err == nil &&
			got.Status.AvailableReplicas >= 1 {
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatal("the MCP server never became available")
}

// attachMCPRoute authors the route as the chart's admission.toolRouteWriters
// identity, with RBAC on httproutes in the tools namespace and nothing else —
// what an administrator would give the team that runs a tool (design 07
// A6.15). It is NOT the operator: until A6.15 this impersonated the operator,
// because A5.9's policy reserved every route naming the assayd Gateway to it,
// and so no real user could publish a tool at all. The route names the `tools`
// listener, and a hostname that is not an Agent's; the same identity is refused
// on `http` (TestTheInstalledRouteReservationKeepsToolRouteWritersOffTheServingListener).
func attachMCPRoute(t *testing.T, ctx context.Context, ns, gwNS, gwName string) *unstructured.Unstructured {
	t.Helper()
	build := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1",
			"kind":       "HTTPRoute",
			"metadata":   map[string]any{"name": "mcp-tools", "namespace": ns},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{
					"name": gwName, "namespace": gwNS, "sectionName": "tools",
				}},
				"hostnames": []any{"mcp.assayd.test"},
				"rules": []any{map[string]any{
					"backendRefs": []any{map[string]any{
						"group": "agentgateway.dev",
						"kind":  "AgentgatewayBackend",
						"name":  "mcp-tools",
					}},
				}},
			},
		}}
	}
	writer := toolRouteWriter(t)
	asWriter := routeWriterClient(t, ctx, writer, ns)
	r := build()
	// The writer deletes it as well as writing it: assayd-gateway-routes
	// reserves DELETE of a route on `tools` to the operator and the tool route
	// writers (design 07 A11). Cleanups run last-registered first, so the
	// writer's Role is still in place when this one runs.
	_ = asWriter.Delete(ctx, build())
	if err := asWriter.Create(ctx, r); err != nil {
		t.Fatalf("author the MCP route as %s, the chart's admission.toolRouteWriters: %v", writer, err)
	}
	t.Cleanup(func() { _ = asWriter.Delete(context.Background(), build()) })
	return r
}

func toolNames(t *testing.T, ctx context.Context, tag, url, host string) map[string]bool {
	t.Helper()
	out := mcpCall(t, ctx, tag, url, host, 2, "tools/list", nil)
	res, _ := out["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	names := map[string]bool{}
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if n, ok := m["name"].(string); ok {
				names[n] = true
			}
		}
	}
	return names
}

func mcpText(t *testing.T, out map[string]any) string {
	t.Helper()
	res, _ := out["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	s, _ := first["text"].(string)
	return s
}

// mcpCall sends one JSON-RPC message through the gateway and decodes the reply.
//
// The reply may be either shape and the caller cannot choose: agentgateway
// answers a successful MCP exchange as Server-Sent Events even when the upstream
// server returned plain JSON, and answers its OWN errors as bare JSON. A parser
// that assumed one would silently see nothing on the other.
func mcpCall(t *testing.T, ctx context.Context, tag, url, host string, id int, method string, params map[string]any) map[string]any {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}
	cmd := fmt.Sprintf(
		"curl -sS --max-time 20 -X POST -H 'Host: %s' -H 'Content-Type: application/json' "+
			"-H 'Accept: application/json, text/event-stream' -d '%s' -o /dev/termination-log %s; exit 0",
		host, string(raw), url)
	return decodeMCPReply(runProbe(t, ctx, tag, cmd))
}

func decodeMCPReply(body string) map[string]any {
	payload := body
	for _, line := range strings.Split(body, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
			payload = strings.TrimSpace(after)
			break
		}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		// Not fatal: the caller retries initialize while the backend resolves, and
		// a 503 body is not JSON.
		return map[string]any{"raw": body}
	}
	return out
}

func ptr[T any](v T) *T { return &v }
