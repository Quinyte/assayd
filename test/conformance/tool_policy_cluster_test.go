//go:build cluster

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Tool policy conformance: gating measurements for design 30's native tool
// policy, run against agentgateway 1.8.1 BEFORE any operator code is written.
//
// These tests ASSERT enforcement, not just attachment. AGENTS.md rule 1 says
// mutation-check every assertion: if the rule does not cause the test to fail
// when removed, the test proves nothing.
//
// FIXTURE SHAPE (design 30 requirement): ONE admin Backend IN THE GATEWAY
// NAMESPACE with ONE `static.host` target. Routes and policies in the same
// namespace. Listener uses `from: Same`.
package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// All objects live in the Gateway namespace (design 30 requirement).
	tpGatewayNS     = "conf-tp-gw"
	tpGateway       = "conf-tp"
	tpBackend       = "conf-tp-backend"
	tpMcpServerDep  = "conf-tp-mcpserver"
	tpMcpServerSvc  = "conf-tp-mcpserver"
	tpCurlPod       = "conf-tp-curl"
	tpCurlPod2      = "conf-tp-curl2"
	tpCurlImage     = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
	tpPort          = 8080
	tpRefusalCode   = -32602 // JSON-RPC error code for unknown resource
	tpRefusalMsg    = "unknown resource"
	tpRateLimitText = "rate limit exceeded"
)

// tpRunID keeps each run's objects apart.
var tpRunID = strconv.FormatInt(time.Now().Unix()%100000, 36)

// tpMcpImage is set by the harness; conformance-cluster.sh exports it.
func tpMcpImage() string {
	img := os.Getenv("CONF_MCP_IMAGE")
	if img == "" {
		return "conf-tp-mcpserver:" + tpRunID
	}
	return img
}

// tpHost returns a unique hostname for a test phase.
func tpHost(name string) string {
	return name + "-" + tpRunID + ".tools.local"
}

// mcpResp holds a parsed MCP JSON-RPC response.
type mcpResp struct {
	code    int
	body    string
	jsonRPC map[string]any
}

// sendMCPFrom sends an MCP JSON-RPC request from a specific pod.
func sendMCPFrom(t *testing.T, pod, gw string, port int, host, method string, params any) mcpResp {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		body["params"] = params
	}
	jsonBody, _ := json.Marshal(body)

	args := []string{"exec", pod, "-n", tpGatewayNS, "--", "curl", "-sS", "--max-time", "15",
		"-X", "POST", "-H", "Host: " + host,
		"-H", "Content-Type: application/json",
		"-H", "Accept: application/json, text/event-stream",
		"-d", string(jsonBody), "-w", "\n%{http_code}",
		fmt.Sprintf("http://%s:%d/mcp", gw, port)}
	out, _ := kubectl(t, args...)

	resp := mcpResp{}
	i := strings.LastIndex(out, "\n")
	if i >= 0 {
		resp.code, _ = strconv.Atoi(strings.TrimSpace(out[i+1:]))
		resp.body = out[:i]
	} else {
		resp.body = out
	}

	// Parse SSE format
	payload := resp.body
	for _, line := range strings.Split(resp.body, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
			payload = strings.TrimSpace(after)
			break
		}
	}
	_ = json.Unmarshal([]byte(payload), &resp.jsonRPC)
	return resp
}

// sendMCPNotification sends a JSON-RPC notification (no id field).
func sendMCPNotification(t *testing.T, gw string, port int, host, method string, params any) mcpResp {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		body["params"] = params
	}
	jsonBody, _ := json.Marshal(body)

	args := []string{"exec", tpCurlPod, "-n", tpGatewayNS, "--", "curl", "-sS", "--max-time", "15",
		"-X", "POST", "-H", "Host: " + host,
		"-H", "Content-Type: application/json",
		"-H", "Accept: application/json, text/event-stream",
		"-d", string(jsonBody), "-w", "\n%{http_code}",
		fmt.Sprintf("http://%s:%d/mcp", gw, port)}
	out, _ := kubectl(t, args...)

	resp := mcpResp{}
	i := strings.LastIndex(out, "\n")
	if i >= 0 {
		resp.code, _ = strconv.Atoi(strings.TrimSpace(out[i+1:]))
		resp.body = out[:i]
	} else {
		resp.body = out
	}
	return resp
}

// sendMCP sends from the first curl pod.
func sendMCP(t *testing.T, gw string, port int, host, method string, params any) mcpResp {
	return sendMCPFrom(t, tpCurlPod, gw, port, host, method, params)
}

// toolNames extracts tool names from a tools/list response.
func toolNames(resp mcpResp) map[string]bool {
	names := map[string]bool{}
	res, _ := resp.jsonRPC["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if n, ok := m["name"].(string); ok {
				names[n] = true
			}
		}
	}
	return names
}

// mcpError extracts the error message and code from a JSON-RPC error response.
func mcpError(resp mcpResp) (code int, msg string) {
	if err, ok := resp.jsonRPC["error"].(map[string]any); ok {
		if c, ok := err["code"].(float64); ok {
			code = int(c)
		}
		if m, ok := err["message"].(string); ok {
			msg = m
		}
	}
	return
}

// mcpResultText extracts the text content from a successful MCP result.
func mcpResultText(resp mcpResp) string {
	res, _ := resp.jsonRPC["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	return text
}

// requireSuccess asserts HTTP 200 with expected echo result and no error.
// An empty 200 is a failure.
func requireSuccess(t *testing.T, resp mcpResp, expectedSubstr, context string) {
	t.Helper()
	if resp.code != 200 {
		t.Fatalf("%s: expected HTTP 200, got %d: %s", context, resp.code, resp.body)
	}
	if _, errMsg := mcpError(resp); errMsg != "" {
		t.Fatalf("%s: unexpected error: %s", context, resp.body)
	}
	res, _ := resp.jsonRPC["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("%s: result.isError=true: %s", context, resp.body)
	}
	text := mcpResultText(resp)
	if text == "" {
		t.Fatalf("%s: empty result text: %s", context, resp.body)
	}
	if !strings.Contains(text, expectedSubstr) {
		t.Fatalf("%s: expected result containing %q, got %q", context, expectedSubstr, text)
	}
}

// requireThrottle asserts HTTP 200 with isError:true and rate-limit text.
func requireThrottle(t *testing.T, resp mcpResp, context string) {
	t.Helper()
	if resp.code != 200 {
		t.Fatalf("%s: expected HTTP 200 for throttle, got %d: %s", context, resp.code, resp.body)
	}
	res, _ := resp.jsonRPC["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("%s: expected result.isError=true for throttle: %s", context, resp.body)
	}
	text := mcpResultText(resp)
	if !strings.Contains(text, tpRateLimitText) {
		t.Fatalf("%s: expected throttle text containing %q, got %q", context, tpRateLimitText, text)
	}
}

// requireRefusal asserts the specific JSON-RPC refusal code and message.
func requireRefusal(t *testing.T, resp mcpResp, context string) {
	t.Helper()
	code, msg := mcpError(resp)
	if code != tpRefusalCode {
		t.Fatalf("%s: expected error code %d, got %d: %s", context, tpRefusalCode, code, resp.body)
	}
	if msg != tpRefusalMsg {
		t.Fatalf("%s: expected error message %q, got %q", context, tpRefusalMsg, msg)
	}
}

// waitForMCP retries until the MCP backend answers (not 503).
func waitForMCP(t *testing.T, gw string, port int, host string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp := sendMCP(t, gw, port, host, "tools/list", nil)
		if resp.code == 200 && resp.jsonRPC["result"] != nil {
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("MCP backend at %s never became ready", host)
}

// readRouteReport reads the route's status for the specified Gateway.
func readRouteReport(t *testing.T, route string) (map[string]ancestorCondition, int64, string) {
	t.Helper()
	return readRouteReportOn(t, tpGatewayNS, tpGatewayNS, tpGateway, route)
}

// requireRouteAcceptedCurrent requires the route's status to show Accepted=True
// reason Accepted and ResolvedRefs=True at the route's current generation.
func requireRouteAcceptedCurrent(t *testing.T, route, context string) {
	t.Helper()
	conds, gen, problem := readRouteReport(t, route)
	if problem != "" {
		t.Fatalf("%s: %s", context, problem)
	}
	acc, hasAcc := conds["Accepted"]
	refs, hasRefs := conds["ResolvedRefs"]
	if !hasAcc || acc.Status != "True" || acc.Reason != "Accepted" {
		t.Fatalf("%s: route %s at gen %d has Accepted=%s reason=%s, want Accepted=True reason=Accepted",
			context, route, gen, acc.Status, acc.Reason)
	}
	if !hasRefs || refs.Status != "True" {
		t.Fatalf("%s: route %s at gen %d has ResolvedRefs=%s, want True",
			context, route, gen, refs.Status)
	}
}

// readPolicyReport reads the policy's status for the specified Gateway.
func readPolicyReport(t *testing.T, policy string) (ancestorReport, string, bool) {
	t.Helper()
	return readPolicyAncestorOn(t, tpGatewayNS, tpGatewayNS, tpGateway, policy)
}

// requirePolicyConvergedCurrent requires the policy's status to show Accepted=True
// reason Valid and Attached=True at the policy's current generation.
func requirePolicyConvergedCurrent(t *testing.T, policy, context string) {
	t.Helper()
	rep, raw, current := readPolicyReport(t, policy)
	if !current {
		t.Fatalf("%s: policy %s status is not current: %s", context, policy, raw)
	}
	if !rep.converged() {
		t.Fatalf("%s: policy %s not converged: %s", context, policy, raw)
	}
}

// logProxyInfo logs the proxy image digest and replica count.
func logProxyInfo(t *testing.T) {
	t.Helper()
	// Get proxy pod image ID (digest)
	out, _ := kubectl(t, "get", "pods", "-n", tpGatewayNS, "-l", "gateway.networking.k8s.io/gateway-name="+tpGateway,
		"-o", "jsonpath={.items[0].status.containerStatuses[0].imageID}")
	t.Logf("Proxy image ID: %s", strings.TrimSpace(out))

	// Get replica count
	out, _ = kubectl(t, "get", "deploy", tpGateway, "-n", tpGatewayNS, "-o", "jsonpath={.status.replicas}")
	t.Logf("Proxy replicas: %s", strings.TrimSpace(out))
}

// tpFixture sets up the shared fixture for all tool policy tests.
func tpFixture(t *testing.T) string {
	t.Helper()
	requireSliceAgentgateway(t)

	mcpImg := tpMcpImage()
	t.Logf("MCP server image: %s", mcpImg)

	// Create namespace and Gateway with from: Same
	if err := apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata: {name: %s}
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: %s, namespace: %s}
spec:
  gatewayClassName: agentgateway
  listeners:
  - name: http
    port: %d
    protocol: HTTP
    allowedRoutes: {namespaces: {from: Same}}`,
		tpGatewayNS, tpGateway, tpGatewayNS, tpPort)); err != nil {
		t.Fatal(err)
	}

	// Deploy the MCP server
	if err := apply(t, fmt.Sprintf(`
apiVersion: apps/v1
kind: Deployment
metadata: {name: %s, namespace: %s}
spec:
  replicas: 1
  selector: {matchLabels: {app: %s}}
  template:
    metadata: {labels: {app: %s}}
    spec:
      containers:
      - name: mcpserver
        image: %s
        imagePullPolicy: IfNotPresent
        ports: [{containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: %s, namespace: %s}
spec:
  selector: {app: %s}
  ports: [{port: 8080, targetPort: 8080}]`,
		tpMcpServerDep, tpGatewayNS, tpMcpServerDep, tpMcpServerDep, mcpImg,
		tpMcpServerSvc, tpGatewayNS, tpMcpServerDep)); err != nil {
		t.Fatal(err)
	}

	// Design 30 shape: Backend with static.host target in Gateway namespace.
	// NOTE: static.port is REQUIRED (measured finding).
	mcpHost := fmt.Sprintf("%s.%s.svc.cluster.local", tpMcpServerSvc, tpGatewayNS)
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata: {name: %s, namespace: %s}
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: %s
        port: 8080`,
		tpBackend, tpGatewayNS, mcpHost)); err != nil {
		t.Fatal(err)
	}

	// Deploy curl Pods for traffic (two sources for G4 bucket isolation)
	if err := apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  restartPolicy: Never
  containers:
  - name: c
    image: %s
    command: ["sleep", "infinity"]
---
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  restartPolicy: Never
  containers:
  - name: c
    image: %s
    command: ["sleep", "infinity"]`,
		tpCurlPod, tpGatewayNS, tpCurlImage,
		tpCurlPod2, tpGatewayNS, tpCurlImage)); err != nil {
		t.Fatal(err)
	}

	// Wait for Gateway, MCP server, and both curl pods
	for _, args := range [][]string{
		{"wait", "--for=condition=Programmed", "gateway/" + tpGateway, "-n", tpGatewayNS, "--timeout=300s"},
		{"rollout", "status", "deploy/" + tpGateway, "-n", tpGatewayNS, "--timeout=600s"},
		{"rollout", "status", "deploy/" + tpMcpServerDep, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod2, "-n", tpGatewayNS, "--timeout=300s"},
	} {
		if out, err := kubectl(t, args...); err != nil {
			ev, _ := kubectl(t, "get", "events", "-A", "--sort-by=.lastTimestamp")
			t.Fatalf("fixture not ready at `kubectl %s`: %s\nrecent events:\n%s",
				strings.Join(args, " "), out, tail(ev, 20))
		}
	}

	logProxyInfo(t)

	out, err := kubectl(t, "get", "svc", "-n", tpGatewayNS,
		"-l", "gateway.networking.k8s.io/gateway-name="+tpGateway, "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("Gateway %s/%s has no Service: %s", tpGatewayNS, tpGateway, out)
	}
	return strings.TrimSpace(out) + "." + tpGatewayNS + ".svc.cluster.local"
}

// cleanupRoute deletes a route and its policy idempotently.
func cleanupRoute(t *testing.T, route, policy string) {
	t.Helper()
	_, _ = kubectl(t, "delete", "httproute", route, "-n", tpGatewayNS, "--ignore-not-found", "--wait=false")
	if policy != "" {
		_, _ = kubectl(t, "delete", "agentgatewaypolicy", policy, "-n", tpGatewayNS, "--ignore-not-found", "--wait=false")
	}
}

// TestSliceToolPolicyG1RouteAttachedAuthorization measures whether route-attached
// backend.mcp.authorization is enforced on 1.8.1.
func TestSliceToolPolicyG1RouteAttachedAuthorization(t *testing.T) {
	gw := tpFixture(t)
	routeA := "g1-route-a-" + tpRunID
	routeB := "g1-route-b-" + tpRunID
	policyA := "g1-pol-a-" + tpRunID
	policyB := "g1-pol-b-" + tpRunID
	hostA := tpHost("g1-a")
	hostB := tpHost("g1-b")

	t.Cleanup(func() {
		cleanupRoute(t, routeA, policyA)
		cleanupRoute(t, routeB, policyB)
	})

	// Create routes with backendRefs
	if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]`,
		routeA, tpGatewayNS, tpGateway, tpGatewayNS, hostA, tpBackend,
		routeB, tpGatewayNS, tpGateway, tpGatewayNS, hostB, tpBackend)); err != nil {
		t.Fatal(err)
	}

	waitForMCP(t, gw, tpPort, hostA, 2*time.Minute)
	waitForMCP(t, gw, tpPort, hostB, 30*time.Second)

	// BASELINE: before any policy, BOTH tools are visible
	listABaseline := sendMCP(t, gw, tpPort, hostA, "tools/list", nil)
	namesA := toolNames(listABaseline)
	t.Logf("Baseline Route A tools/list: %v", namesA)
	if !namesA["echo_text"] || !namesA["delete_everything"] {
		t.Fatalf("baseline failed: without policy, Route A must show both tools: %v", namesA)
	}

	// Apply policies
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  backend:
    mcp:
      authorization:
        action: Require
        policy:
          matchExpressions: ['mcp.tool.name == "echo_text"']
---
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  backend:
    mcp:
      authorization:
        action: Require
        policy:
          matchExpressions: ['mcp.tool.name == "delete_everything"']`,
		policyA, tpGatewayNS, routeA,
		policyB, tpGatewayNS, routeB)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyA, "policy A")
	requirePolicyConvergedCurrent(t, policyB, "policy B")
	time.Sleep(5 * time.Second)

	// G1a: Route A tools/list should show ONLY echo_text
	var listAFiltered mcpResp
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		listAFiltered = sendMCP(t, gw, tpPort, hostA, "tools/list", nil)
		names := toolNames(listAFiltered)
		if !names["delete_everything"] {
			break
		}
		time.Sleep(3 * time.Second)
	}
	namesAFiltered := toolNames(listAFiltered)
	t.Logf("Route A tools/list (with policy): %v", namesAFiltered)

	if namesAFiltered["delete_everything"] {
		t.Errorf("Route A still shows delete_everything - policy not enforced: %v", namesAFiltered)
	}
	if !namesAFiltered["echo_text"] {
		t.Errorf("Route A does not show echo_text - policy filtered wrong tool: %v", namesAFiltered)
	}

	// G1b: Route A tools/call echo_text should succeed with expected result
	callEchoA := sendMCP(t, gw, tpPort, hostA, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Route A tools/call echo_text: HTTP %d, body=%s", callEchoA.code, callEchoA.body)
	requireSuccess(t, callEchoA, "echo: test", "Route A echo_text")

	// G1c: Route A tools/call delete_everything should be REFUSED
	callDeleteA := sendMCP(t, gw, tpPort, hostA, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Route A tools/call delete_everything: HTTP %d, body=%s", callDeleteA.code, callDeleteA.body)
	requireRefusal(t, callDeleteA, "Route A delete_everything")

	// G1d: Route B tools/list should show ONLY delete_everything
	listBFiltered := sendMCP(t, gw, tpPort, hostB, "tools/list", nil)
	namesBFiltered := toolNames(listBFiltered)
	t.Logf("Route B tools/list (with policy): %v", namesBFiltered)

	if namesBFiltered["echo_text"] {
		t.Errorf("Route B still shows echo_text - policy not enforced: %v", namesBFiltered)
	}
	if !namesBFiltered["delete_everything"] {
		t.Errorf("Route B does not show delete_everything - policy filtered wrong tool: %v", namesBFiltered)
	}

	// G1e: Route B tools/call delete_everything should succeed
	callDeleteB := sendMCP(t, gw, tpPort, hostB, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Route B tools/call delete_everything: HTTP %d", callDeleteB.code)
	requireSuccess(t, callDeleteB, "deleted nothing", "Route B delete_everything")

	// G1f: Route B tools/call echo_text should be REFUSED
	callEchoB := sendMCP(t, gw, tpPort, hostB, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Route B tools/call echo_text: HTTP %d, body=%s", callEchoB.code, callEchoB.body)
	requireRefusal(t, callEchoB, "Route B echo_text")

	// --- MUTATION CHECK: Remove policy A, denied call SUCCEEDS ---
	t.Log("Mutation: removing policy A")
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyA, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete policy A: %v", err)
	}
	time.Sleep(5 * time.Second)

	callDeleteAfterMutation := sendMCP(t, gw, tpPort, hostA, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("After mutation, Route A tools/call delete_everything: HTTP %d, body=%s",
		callDeleteAfterMutation.code, callDeleteAfterMutation.body)
	requireSuccess(t, callDeleteAfterMutation, "deleted nothing", "mutation: delete_everything should succeed")
}

// TestSliceToolPolicyG2Staging measures the staging pattern.
func TestSliceToolPolicyG2Staging(t *testing.T) {
	gw := tpFixture(t)
	route := "g2-route-" + tpRunID
	policy := "g2-pol-" + tpRunID
	host := tpHost("g2")

	t.Cleanup(func() { cleanupRoute(t, route, policy) })

	// Step 1: Create route PREPARED (no backendRefs)
	if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]`,
		route, tpGatewayNS, tpGateway, tpGatewayNS, host)); err != nil {
		t.Fatal(err)
	}

	// Wait for route status to be current
	time.Sleep(3 * time.Second)

	// Read backendless route's status: require EXACT, CURRENT tuple
	requireRouteAcceptedCurrent(t, route, "backendless route before policy")

	// Step 2: Write policy targeting the route
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  backend:
    mcp:
      authorization:
        action: Require
        policy:
          matchExpressions: ['mcp.tool.name == "echo_text"']`,
		policy, tpGatewayNS, route)); err != nil {
		t.Fatal(err)
	}

	// Step 3: Require policy Accepted=True/Valid AND Attached=True at current gen BEFORE publishing
	requirePolicyConvergedCurrent(t, policy, "policy on backendless route before publish")

	// Step 4: Add backendRef (publish)
	if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]`,
		route, tpGatewayNS, tpGateway, tpGatewayNS, host, tpBackend)); err != nil {
		t.Fatal(err)
	}

	// Step 5: Verify routes serve with filtering - non-empty filtered list
	waitForMCP(t, gw, tpPort, host, 2*time.Minute)
	time.Sleep(5 * time.Second)

	listWithBackend := sendMCP(t, gw, tpPort, host, "tools/list", nil)
	names := toolNames(listWithBackend)
	t.Logf("After backend added, tools/list: %v", names)

	if len(names) == 0 {
		t.Errorf("After backend added, tools/list should be non-empty")
	}
	if names["delete_everything"] {
		t.Errorf("After staging, policy should filter delete_everything: %v", names)
	}
	if !names["echo_text"] {
		t.Errorf("After staging, echo_text should be visible: %v", names)
	}
}

// TestSliceToolPolicyG3RequireVsInheritedAllow measures Require vs an inherited Allow.
// Uses a RESTRICTIVE Gateway Allow that changes control route behavior.
func TestSliceToolPolicyG3RequireVsInheritedAllow(t *testing.T) {
	gw := tpFixture(t)
	routeTest := "g3-route-test-" + tpRunID
	routeCtrl := "g3-route-ctrl-" + tpRunID
	policyRoute := "g3-pol-route-" + tpRunID
	policyGateway := "g3-pol-gw-" + tpRunID
	hostTest := tpHost("g3-test")
	hostCtrl := tpHost("g3-ctrl")

	t.Cleanup(func() {
		cleanupRoute(t, routeTest, policyRoute)
		cleanupRoute(t, routeCtrl, "")
		_, _ = kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", tpGatewayNS, "--ignore-not-found", "--wait=false")
	})

	// Create test route and control route
	if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]`,
		routeTest, tpGatewayNS, tpGateway, tpGatewayNS, hostTest, tpBackend,
		routeCtrl, tpGatewayNS, tpGateway, tpGatewayNS, hostCtrl, tpBackend)); err != nil {
		t.Fatal(err)
	}

	waitForMCP(t, gw, tpPort, hostTest, 2*time.Minute)
	waitForMCP(t, gw, tpPort, hostCtrl, 30*time.Second)

	// Apply route-level policy: Require echo_text only on TEST route
	// Control route has NO route policy
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  backend:
    mcp:
      authorization:
        action: Require
        policy:
          matchExpressions: ['mcp.tool.name == "echo_text"']`,
		policyRoute, tpGatewayNS, routeTest)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyRoute, "route policy")
	time.Sleep(5 * time.Second)

	// Before Gateway Allow: control route should allow delete_everything
	callDeleteCtrlBefore := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route BEFORE Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteCtrlBefore.code, callDeleteCtrlBefore.body)
	requireSuccess(t, callDeleteCtrlBefore, "deleted nothing", "control route before Allow should succeed")

	// Add RESTRICTIVE Gateway-level Allow policy (allow ONLY echo_text)
	// This will CHANGE the control route's behavior: delete_everything will be refused
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s}
  backend:
    mcp:
      authorization:
        action: Allow
        policy:
          matchExpressions: ['mcp.tool.name == "echo_text"']`,
		policyGateway, tpGatewayNS, tpGateway)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyGateway, "Gateway Allow policy")
	time.Sleep(5 * time.Second)

	// Control route: Gateway Allow is LIVE - delete_everything now REFUSED (transition asserted)
	var callDeleteCtrlAfter mcpResp
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		callDeleteCtrlAfter = sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
			"name": "delete_everything", "arguments": map[string]any{"text": "test"},
		})
		if _, errMsg := mcpError(callDeleteCtrlAfter); errMsg != "" {
			break
		}
		time.Sleep(3 * time.Second)
	}
	t.Logf("Control route AFTER Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteCtrlAfter.code, callDeleteCtrlAfter.body)
	requireRefusal(t, callDeleteCtrlAfter, "control route: Gateway Allow should restrict delete_everything")

	// Control route: echo_text should still work (allowed by Gateway Allow)
	callEchoCtrlAfter := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route AFTER Gateway Allow, echo_text: HTTP %d", callEchoCtrlAfter.code)
	requireSuccess(t, callEchoCtrlAfter, "echo: test", "control route: echo_text should still work")

	// Test route: delete_everything STILL refused (Require + Gateway Allow both exclude it)
	callDeleteTest := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route after Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteTest.code, callDeleteTest.body)
	requireRefusal(t, callDeleteTest, "test route: Require still refuses delete_everything")

	// Test route: echo_text should work (allowed by both Require and Gateway Allow)
	callEchoTest := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route after Gateway Allow, echo_text: HTTP %d", callEchoTest.code)
	requireSuccess(t, callEchoTest, "echo: test", "test route: echo_text should work")

	// Try Override on MCP authorization (CRD validation should reject)
	overridePolicy := "g3-override-" + tpRunID
	overrideManifest := fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s}
  strategy:
    inheritance: Override
  backend:
    mcp:
      authorization:
        action: Allow
        policy:
          matchExpressions: ['true']`, overridePolicy, tpGatewayNS, tpGateway)

	applyErr := apply(t, overrideManifest)
	expectedRejection := "strategy.inheritance may only be set on traffic policies"
	if applyErr == nil {
		t.Cleanup(func() {
			_, _ = kubectl(t, "delete", "agentgatewaypolicy", overridePolicy, "-n", tpGatewayNS, "--ignore-not-found")
		})
		t.Fatalf("Override on MCP authorization should be rejected by CRD")
	}
	if !strings.Contains(applyErr.Error(), expectedRejection) {
		t.Fatalf("Override rejection should contain %q, got: %v", expectedRejection, applyErr)
	}
	t.Logf("Override correctly rejected: %v", applyErr)
}

// TestSliceToolPolicyG4RateLimit measures route-targeted traffic.rateLimit.conditional.
func TestSliceToolPolicyG4RateLimit(t *testing.T) {
	gw := tpFixture(t)

	// Helper to create a fresh route/policy pair with rate limit
	createLimitedRoute := func(name, host string, limit int) (routeName, policyName string) {
		routeName = "g4-route-" + name + "-" + tpRunID
		policyName = "g4-pol-" + name + "-" + tpRunID
		t.Cleanup(func() { cleanupRoute(t, routeName, policyName) })

		if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]
---
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  traffic:
    rateLimit:
      conditional:
      - condition: 'mcp.methodName == "tools/call"'
        policy:
          local:
          - requests: %d
            unit: Minutes
            key: source.address`,
			routeName, tpGatewayNS, tpGateway, tpGatewayNS, host, tpBackend,
			policyName, tpGatewayNS, routeName, limit)); err != nil {
			t.Fatal(err)
		}

		waitForMCP(t, gw, tpPort, host, 2*time.Minute)
		requirePolicyConvergedCurrent(t, policyName, "rate limit policy")
		time.Sleep(3 * time.Second)
		return
	}

	// --- Phase 1: MCP setup under active limiter, then 5+throttle ---
	t.Log("Phase 1: MCP setup under active limiter")
	hostP1 := tpHost("g4-p1")
	_, _ = createLimitedRoute("p1", hostP1, 5)

	// MCP setup: initialize
	initResp := sendMCP(t, gw, tpPort, hostP1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "conformance", "version": "0"},
	})
	t.Logf("initialize: HTTP %d, body=%s", initResp.code, initResp.body)
	if initResp.code != 200 {
		t.Fatalf("initialize should succeed, got HTTP %d", initResp.code)
	}

	// MCP setup: notifications/initialized (no id, expect 202 or server response)
	notifyResp := sendMCPNotification(t, gw, tpPort, hostP1, "notifications/initialized", nil)
	t.Logf("notifications/initialized: HTTP %d, body=%s", notifyResp.code, notifyResp.body)
	// 202 or any non-error response is acceptable

	// MCP setup: tools/list
	listResp := sendMCP(t, gw, tpPort, hostP1, "tools/list", nil)
	t.Logf("tools/list: HTTP %d", listResp.code)
	if listResp.code != 200 {
		t.Fatalf("tools/list should succeed, got HTTP %d", listResp.code)
	}

	// Verify full 5-call budget remains after setup
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostP1, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": fmt.Sprintf("call-%d", i)},
		})
		t.Logf("tools/call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("call #%d should succeed", i))
	}

	// 6th should throttle
	throttleResp := sendMCP(t, gw, tpPort, hostP1, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "call-6"},
	})
	t.Logf("tools/call #6 (throttle): HTTP %d, body=%s", throttleResp.code, throttleResp.body)
	requireThrottle(t, throttleResp, "call #6 should be throttled")

	// --- Phase 1b: Test setup on KNOWN-EXHAUSTED bucket ---
	t.Log("Phase 1b: MCP setup on exhausted bucket")
	// Same route is exhausted; setup should still work
	initExhausted := sendMCP(t, gw, tpPort, hostP1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "conformance", "version": "0"},
	})
	t.Logf("initialize on exhausted: HTTP %d", initExhausted.code)
	if initExhausted.code != 200 {
		t.Errorf("initialize should succeed even on exhausted bucket, got HTTP %d", initExhausted.code)
	}

	listExhausted := sendMCP(t, gw, tpPort, hostP1, "tools/list", nil)
	t.Logf("tools/list on exhausted: HTTP %d", listExhausted.code)
	if listExhausted.code != 200 {
		t.Errorf("tools/list should succeed even on exhausted bucket, got HTTP %d", listExhausted.code)
	}

	// tools/call should still be throttled
	callExhausted := sendMCP(t, gw, tpPort, hostP1, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "exhausted"},
	})
	t.Logf("tools/call on exhausted: HTTP %d, body=%s", callExhausted.code, callExhausted.body)
	requireThrottle(t, callExhausted, "tools/call on exhausted bucket should still throttle")

	// --- Phase 2: Create B first, then A, exhaust B first (true reverse order) ---
	t.Log("Phase 2: Create B first, exhaust B first")
	hostB := tpHost("g4-p2-b")
	hostA := tpHost("g4-p2-a")

	// Create B FIRST
	_, _ = createLimitedRoute("p2-b", hostB, 5)
	// Then create A
	_, _ = createLimitedRoute("p2-a", hostA, 5)

	// Exhaust B (the FIRST-created route)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostB, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "b"},
		})
		t.Logf("Route B call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Route B call #%d should succeed", i))
	}
	throttleB := sendMCP(t, gw, tpPort, hostB, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "b"},
	})
	t.Logf("Route B #6 (throttle): HTTP %d, body=%s", throttleB.code, throttleB.body)
	requireThrottle(t, throttleB, "Route B #6 should be throttled")

	// A still has full budget (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostA, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "a"},
		})
		t.Logf("Route A call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Route A call #%d should succeed (B exhausted, A independent)", i))
	}
	throttleA := sendMCP(t, gw, tpPort, hostA, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "a"},
	})
	t.Logf("Route A #6 (throttle): HTTP %d, body=%s", throttleA.code, throttleA.body)
	requireThrottle(t, throttleA, "Route A #6 should be throttled")

	// --- Phase 3: Second source Pod has own bucket ---
	t.Log("Phase 3: Second source Pod has own bucket")
	hostP3 := tpHost("g4-p3")
	_, _ = createLimitedRoute("p3", hostP3, 5)

	// Exhaust Pod 1's bucket (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCPFrom(t, tpCurlPod, gw, tpPort, hostP3, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "pod1"},
		})
		t.Logf("Pod 1 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Pod 1 call #%d should succeed", i))
	}
	throttlePod1 := sendMCPFrom(t, tpCurlPod, gw, tpPort, hostP3, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "pod1"},
	})
	t.Logf("Pod 1 #6 (throttle): HTTP %d, body=%s", throttlePod1.code, throttlePod1.body)
	requireThrottle(t, throttlePod1, "Pod 1 #6 should be throttled")

	// Pod 2 gets independent bucket (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCPFrom(t, tpCurlPod2, gw, tpPort, hostP3, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "pod2"},
		})
		t.Logf("Pod 2 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Pod 2 call #%d should succeed (independent bucket)", i))
	}
	throttlePod2 := sendMCPFrom(t, tpCurlPod2, gw, tpPort, hostP3, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "pod2"},
	})
	t.Logf("Pod 2 #6 (throttle): HTTP %d, body=%s", throttlePod2.code, throttlePod2.body)
	requireThrottle(t, throttlePod2, "Pod 2 #6 should be throttled")

	// --- Phase 4: Control with 100 requests (6 all succeed) ---
	t.Log("Phase 4: Control with high limit")
	hostCtrl := tpHost("g4-ctrl")
	_, _ = createLimitedRoute("ctrl", hostCtrl, 100)

	for i := 1; i <= 6; i++ {
		resp := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "ctrl"},
		})
		t.Logf("High limit call #%d: HTTP %d", i, resp.code)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("High limit call #%d should succeed", i))
	}
}

// TestSliceToolPolicyG5TrafficOverride measures whether a Gateway-level traffic
// Override replaces a route's limiter while the route policy still reads Attached=True.
// Uses the SAME route throughout with fresh buckets per phase (via fresh client source).
func TestSliceToolPolicyG5TrafficOverride(t *testing.T) {
	gw := tpFixture(t)

	route := "g5-route-" + tpRunID
	policyRoute := "g5-pol-route-" + tpRunID
	policyGateway := "g5-pol-gw-" + tpRunID
	host := tpHost("g5")

	// Use unique client "sources" by using different hosts to get fresh buckets
	// (key is source.address, but we'll recreate the limiter policy to reset)

	t.Cleanup(func() {
		cleanupRoute(t, route, policyRoute)
		_, _ = kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", tpGatewayNS, "--ignore-not-found", "--wait=false")
	})

	// Create route with backend
	if err := apply(t, fmt.Sprintf(`
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]
    backendRefs: [{group: agentgateway.dev, kind: AgentgatewayBackend, name: %s}]`,
		route, tpGatewayNS, tpGateway, tpGatewayNS, host, tpBackend)); err != nil {
		t.Fatal(err)
	}

	waitForMCP(t, gw, tpPort, host, 2*time.Minute)

	// --- Phase 1: Route limit 3 ---
	t.Log("Phase 1: Route limit 3")
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  traffic:
    rateLimit:
      conditional:
      - condition: 'mcp.methodName == "tools/call"'
        policy:
          local:
          - requests: 3
            unit: Minutes
            key: source.address`,
		policyRoute, tpGatewayNS, route)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyRoute, "route policy phase 1")
	time.Sleep(3 * time.Second)

	// 3 succeed, 4th throttled
	for i := 1; i <= 3; i++ {
		resp := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p1"},
		})
		t.Logf("Phase 1 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 1 call #%d should succeed", i))
	}
	throttleP1 := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p1"},
	})
	t.Logf("Phase 1 #4 (throttle): HTTP %d, body=%s", throttleP1.code, throttleP1.body)
	requireThrottle(t, throttleP1, "Phase 1 #4 should be throttled")

	// Check route policy is Attached=True
	rep1, raw1, _ := readPolicyReport(t, policyRoute)
	t.Logf("Route policy phase 1: %s", raw1)
	if rep1.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should be Attached=True in phase 1")
	}

	// --- Phase 2: Gateway Override limit 5 ---
	// First, delete and recreate route policy to reset bucket
	t.Log("Phase 2: Gateway Override limit 5 (recreate route policy for fresh bucket)")
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyRoute, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete route policy: %v", err)
	}
	time.Sleep(2 * time.Second)

	// Recreate route policy
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  traffic:
    rateLimit:
      conditional:
      - condition: 'mcp.methodName == "tools/call"'
        policy:
          local:
          - requests: 3
            unit: Minutes
            key: source.address`,
		policyRoute, tpGatewayNS, route)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyRoute, "route policy phase 2")

	// Add Gateway Override with limit 5
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s}
  strategy:
    inheritance: Override
  traffic:
    rateLimit:
      conditional:
      - condition: 'mcp.methodName == "tools/call"'
        policy:
          local:
          - requests: 5
            unit: Minutes
            key: source.address`,
		policyGateway, tpGatewayNS, tpGateway)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyGateway, "Gateway Override policy")
	time.Sleep(5 * time.Second)

	// 5 calls should succeed (Override replaces route limit)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p2"},
		})
		t.Logf("Phase 2 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 2 call #%d should succeed (Override active)", i))
	}
	throttleP2 := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p2"},
	})
	t.Logf("Phase 2 #6 (throttle): HTTP %d, body=%s", throttleP2.code, throttleP2.body)
	requireThrottle(t, throttleP2, "Phase 2 #6 should be throttled at Override limit 5")

	// Route policy still Attached=True
	rep2, raw2, _ := readPolicyReport(t, policyRoute)
	t.Logf("Route policy phase 2: %s", raw2)
	if rep2.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should still be Attached=True with Override")
	}

	// --- Phase 3: Remove Override, route limit resumes ---
	t.Log("Phase 3: Remove Override (recreate route policy for fresh bucket)")
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete Gateway Override: %v", err)
	}

	// Delete and recreate route policy for fresh bucket
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyRoute, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete route policy: %v", err)
	}
	time.Sleep(2 * time.Second)

	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata: {name: %s, namespace: %s}
spec:
  targetRefs:
  - {group: gateway.networking.k8s.io, kind: HTTPRoute, name: %s}
  traffic:
    rateLimit:
      conditional:
      - condition: 'mcp.methodName == "tools/call"'
        policy:
          local:
          - requests: 3
            unit: Minutes
            key: source.address`,
		policyRoute, tpGatewayNS, route)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrent(t, policyRoute, "route policy phase 3")
	time.Sleep(3 * time.Second)

	// Route limit 3 resumes: 3 succeed, 4th throttled
	for i := 1; i <= 3; i++ {
		resp := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p3"},
		})
		t.Logf("Phase 3 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 3 call #%d should succeed", i))
	}
	throttleP3 := sendMCP(t, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p3"},
	})
	t.Logf("Phase 3 #4 (throttle): HTTP %d, body=%s", throttleP3.code, throttleP3.body)
	requireThrottle(t, throttleP3, "Phase 3 #4 should be throttled (Override removed)")

	// Route policy still Attached=True
	rep3, raw3, _ := readPolicyReport(t, policyRoute)
	t.Logf("Route policy phase 3: %s", raw3)
	if rep3.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should be Attached=True after Override removed")
	}
}
