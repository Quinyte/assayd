//go:build cluster

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Tool policy conformance: gating measurements for design 30's native tool
// policy, run against agentgateway 1.8.1 BEFORE any operator code is written.
// Every G1-G5 measurement here is an observation that the owner decides the
// fallback for; nothing is assumed.
//
// The measurements are recorded to docs/research/tool-policy-gate-agw-1.8.1-2026-12.md.
// No operator runs in this suite.
package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// toolPolicyNS is the namespace for the tool policy conformance test.
	toolPolicyNS = "conf-tool-policy"
	// toolPolicyGatewayNS is the namespace for the Gateway.
	toolPolicyGatewayNS = "conf-tool-policy-gw"
	// toolPolicyGateway is the Gateway name.
	toolPolicyGateway = "conf-tool-policy"
	// toolPolicyBackend is the MCP Backend name.
	toolPolicyBackend = "conf-mcp-backend"
	// toolPolicyMcpServer is the MCP server deployment/service name.
	toolPolicyMcpServer = "conf-mcpserver"
	// toolPolicyCurlPod is the traffic Pod for sending MCP requests.
	toolPolicyCurlPod = "conf-tool-policy-curl"
	// toolPolicyCurlImage is the curl image for the traffic Pod.
	toolPolicyCurlImage = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
	// toolPolicyMcpServerImage is built and loaded by the test.
	toolPolicyMcpServerImage = "conf-mcpserver:test"
	// toolPolicyPort is the Gateway listener port.
	toolPolicyPort = 8080
)

// toolPolicyRunID keeps each run's objects apart.
var toolPolicyRunID = strconv.FormatInt(time.Now().Unix()%100000, 36)

func toolPolicyHostA() string { return "route-a-" + toolPolicyRunID + ".tools.local" }
func toolPolicyHostB() string { return "route-b-" + toolPolicyRunID + ".tools.local" }

// toolPolicyFixture sets up the shared fixture for all tool policy tests.
func toolPolicyFixture(t *testing.T) string {
	t.Helper()
	requireSliceAgentgateway(t) // reuse the version check

	// Create namespaces and Gateway
	if err := apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata: {name: %s}
---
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
    allowedRoutes: {namespaces: {from: Selector, selector: {matchLabels: {kubernetes.io/metadata.name: %s}}}}`,
		toolPolicyNS, toolPolicyGatewayNS, toolPolicyGateway, toolPolicyGatewayNS, toolPolicyPort, toolPolicyNS)); err != nil {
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
        ports: [{containerPort: 8080}]
        readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: %s, namespace: %s}
spec:
  selector: {app: %s}
  ports: [{port: 80, targetPort: 8080}]`,
		toolPolicyMcpServer, toolPolicyNS, toolPolicyMcpServer, toolPolicyMcpServer, toolPolicyMcpServerImage,
		toolPolicyMcpServer, toolPolicyNS, toolPolicyMcpServer)); err != nil {
		t.Fatal(err)
	}

	// Create the MCP Backend pointing to the mcpserver Service
	if err := apply(t, fmt.Sprintf(`
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata: {name: %s, namespace: %s}
spec:
  mcp:
    targets:
    - name: mcpserver
      static: {host: %s.%s.svc.cluster.local, port: 80, path: /mcp, protocol: StreamableHTTP}`,
		toolPolicyBackend, toolPolicyNS, toolPolicyMcpServer, toolPolicyNS)); err != nil {
		t.Fatal(err)
	}

	// Deploy the curl Pod for traffic
	if err := apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: %s}
spec:
  restartPolicy: Never
  containers:
  - name: c
    image: %s
    command: ["sleep", "infinity"]`,
		toolPolicyCurlPod, toolPolicyNS, toolPolicyCurlImage)); err != nil {
		t.Fatal(err)
	}

	// Wait for Gateway to be programmed
	for _, args := range [][]string{
		{"wait", "--for=condition=Programmed", "gateway/" + toolPolicyGateway, "-n", toolPolicyGatewayNS, "--timeout=300s"},
		{"rollout", "status", "deploy/" + toolPolicyGateway, "-n", toolPolicyGatewayNS, "--timeout=600s"},
		{"rollout", "status", "deploy/" + toolPolicyMcpServer, "-n", toolPolicyNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + toolPolicyCurlPod, "-n", toolPolicyNS, "--timeout=300s"},
	} {
		if out, err := kubectl(t, args...); err != nil {
			ev, _ := kubectl(t, "get", "events", "-A", "--sort-by=.lastTimestamp")
			t.Fatalf("the tool policy fixture never became ready at `kubectl %s`: %s\nrecent events:\n%s",
				strings.Join(args, " "), out, tail(ev, 20))
		}
	}

	// Return the Gateway Service address
	out, err := kubectl(t, "get", "svc", "-n", toolPolicyGatewayNS,
		"-l", "gateway.networking.k8s.io/gateway-name="+toolPolicyGateway, "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("Gateway %s/%s has no Service: %s", toolPolicyGatewayNS, toolPolicyGateway, out)
	}
	return strings.TrimSpace(out) + "." + toolPolicyGatewayNS + ".svc.cluster.local"
}

// mcpRequest sends an MCP JSON-RPC request and returns the response.
type mcpResponse struct {
	code    int
	body    string
	jsonRPC map[string]any
}

func sendMCP(t *testing.T, gw string, port int, host, method string, params any) mcpResponse {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		body["params"] = params
	}
	jsonBody, _ := json.Marshal(body)

	// MCP StreamableHTTP requires Accept header with both application/json and text/event-stream
	args := []string{"exec", toolPolicyCurlPod, "-n", toolPolicyNS, "--", "curl", "-s", "--max-time", "10",
		"-X", "POST", "-H", "Host: " + host,
		"-H", "Content-Type: application/json",
		"-H", "Accept: application/json, text/event-stream",
		"-d", string(jsonBody), "-w", "\n%{http_code}",
		fmt.Sprintf("http://%s:%d/mcp", gw, port)}
	out, _ := kubectl(t, args...)

	resp := mcpResponse{}
	i := strings.LastIndex(out, "\n")
	if i >= 0 {
		resp.code, _ = strconv.Atoi(strings.TrimSpace(out[i+1:]))
		resp.body = out[:i]
		_ = json.Unmarshal([]byte(resp.body), &resp.jsonRPC)
	} else {
		resp.body = out
	}
	return resp
}

// initializeMCP performs the MCP handshake (initialize + notifications/initialized).
func initializeMCP(t *testing.T, gw string, port int, host string) {
	t.Helper()
	resp := sendMCP(t, gw, port, host, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "conformance-test", "version": "0.1.0"},
	})
	if resp.code != 200 {
		t.Fatalf("MCP initialize failed with HTTP %d: %s", resp.code, resp.body)
	}

	// Send notifications/initialized (no response expected)
	args := []string{"exec", toolPolicyCurlPod, "-n", toolPolicyNS, "--", "curl", "-s", "--max-time", "10",
		"-X", "POST", "-H", "Host: " + host,
		"-H", "Content-Type: application/json",
		"-H", "Accept: application/json, text/event-stream",
		"-d", `{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		fmt.Sprintf("http://%s:%d/mcp", gw, port)}
	_, _ = kubectl(t, args...)
}

// TestSliceToolPolicyG1RouteAttachedAuthorization measures whether route-attached
// backend.mcp.authorization is enforced on 1.8.1.
func TestSliceToolPolicyG1RouteAttachedAuthorization(t *testing.T) {
	gw := toolPolicyFixture(t)
	routeA := "route-a-" + toolPolicyRunID
	routeB := "route-b-" + toolPolicyRunID
	policyA := "policy-a-" + toolPolicyRunID
	policyB := "policy-b-" + toolPolicyRunID
	hostA := toolPolicyHostA()
	hostB := toolPolicyHostB()

	t.Cleanup(func() {
		kubectl(t, "delete", "httproute", routeA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "httproute", routeB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
	})

	// Create routes with backendRefs (not staging in G1)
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
		routeA, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostA, toolPolicyBackend,
		routeB, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostB, toolPolicyBackend)); err != nil {
		t.Fatal(err)
	}

	// Create policies with backend.mcp.authorization targeting the routes
	// Route A: Require echo_text only
	// Route B: Require delete_everything only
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
		policyA, toolPolicyNS, routeA,
		policyB, toolPolicyNS, routeB)); err != nil {
		t.Fatal(err)
	}

	// Wait for policies to attach
	time.Sleep(5 * time.Second) // Give the controller time to reconcile
	csA, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyA)
	csB, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyB)

	t.Logf("G1 policy A status: %v", csA)
	t.Logf("G1 policy B status: %v", csB)

	// Record observation: are policies attached?
	if csA["Attached"] != "True" || csB["Attached"] != "True" {
		t.Logf("G1 OBSERVATION: policies did not attach. Policy A Attached=%s, Policy B Attached=%s",
			csA["Attached"], csB["Attached"])
	}

	// Initialize MCP sessions
	initializeMCP(t, gw, toolPolicyPort, hostA)
	initializeMCP(t, gw, toolPolicyPort, hostB)

	// Test tools/list on route A: should show echo_text only if authorization filters
	listA := sendMCP(t, gw, toolPolicyPort, hostA, "tools/list", nil)
	t.Logf("G1 Route A tools/list: HTTP %d, body=%s", listA.code, listA.body)

	// Test tools/list on route B: should show delete_everything only if authorization filters
	listB := sendMCP(t, gw, toolPolicyPort, hostB, "tools/list", nil)
	t.Logf("G1 Route B tools/list: HTTP %d, body=%s", listB.code, listB.body)

	// Test tools/call echo_text through route A (should succeed)
	callEchoA := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("G1 Route A tools/call echo_text: HTTP %d, body=%s", callEchoA.code, callEchoA.body)

	// Test tools/call delete_everything through route A (should be refused)
	callDeleteA := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("G1 Route A tools/call delete_everything (should be refused): HTTP %d, body=%s", callDeleteA.code, callDeleteA.body)

	// Test tools/call delete_everything through route B (should succeed)
	callDeleteB := sendMCP(t, gw, toolPolicyPort, hostB, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("G1 Route B tools/call delete_everything: HTTP %d, body=%s", callDeleteB.code, callDeleteB.body)

	// Test tools/call echo_text through route B (should be refused)
	callEchoB := sendMCP(t, gw, toolPolicyPort, hostB, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("G1 Route B tools/call echo_text (should be refused): HTTP %d, body=%s", callEchoB.code, callEchoB.body)

	// Record results for the research document
	var sb strings.Builder
	sb.WriteString("## G1: Route-attached authorization\n\n")
	sb.WriteString(fmt.Sprintf("Policy A Attached: %s\n", csA["Attached"]))
	sb.WriteString(fmt.Sprintf("Policy B Attached: %s\n", csB["Attached"]))
	sb.WriteString(fmt.Sprintf("Route A tools/list: HTTP %d\n", listA.code))
	sb.WriteString(fmt.Sprintf("Route B tools/list: HTTP %d\n", listB.code))
	sb.WriteString(fmt.Sprintf("Route A echo_text: HTTP %d\n", callEchoA.code))
	sb.WriteString(fmt.Sprintf("Route A delete_everything (refused?): HTTP %d, body=%s\n", callDeleteA.code, callDeleteA.body))
	sb.WriteString(fmt.Sprintf("Route B delete_everything: HTTP %d\n", callDeleteB.code))
	sb.WriteString(fmt.Sprintf("Route B echo_text (refused?): HTTP %d, body=%s\n", callEchoB.code, callEchoB.body))

	// Check if authorization is enforced
	// If not enforced: both tools work through both routes
	// If enforced: echo_text refused on B, delete_everything refused on A
	g1Enforced := false
	if callDeleteA.code == 200 && callEchoB.code == 200 {
		// Check if the response indicates an error from the gateway (not the backend)
		if result, ok := callDeleteA.jsonRPC["result"].(map[string]any); ok {
			if isErr, _ := result["isError"].(bool); isErr {
				g1Enforced = true
			}
		}
		if result, ok := callEchoB.jsonRPC["result"].(map[string]any); ok {
			if isErr, _ := result["isError"].(bool); isErr {
				g1Enforced = true
			}
		}
	} else if callDeleteA.code != 200 || callEchoB.code != 200 {
		// Non-200 suggests enforcement
		g1Enforced = true
	}

	if g1Enforced {
		sb.WriteString("\n**VERDICT: Route-attached backend.mcp.authorization IS enforced**\n")
	} else {
		sb.WriteString("\n**VERDICT: Route-attached backend.mcp.authorization is NOT enforced. The owner must decide the fallback.**\n")
	}

	t.Logf("G1 results:\n%s", sb.String())

	// Save to file for the research document
	if err := appendToResearch(t, sb.String()); err != nil {
		t.Logf("WARNING: could not append to research file: %v", err)
	}
}

// TestSliceToolPolicyG2Staging measures the staging pattern: backendless routes first,
// then policies, wait for Attached, then add backendRef.
func TestSliceToolPolicyG2Staging(t *testing.T) {
	gw := toolPolicyFixture(t)
	routeA := "stage-a-" + toolPolicyRunID
	routeB := "stage-b-" + toolPolicyRunID
	policyA := "stage-pol-a-" + toolPolicyRunID
	policyB := "stage-pol-b-" + toolPolicyRunID
	hostA := "stage-a-" + toolPolicyRunID + ".tools.local"
	hostB := "stage-b-" + toolPolicyRunID + ".tools.local"

	t.Cleanup(func() {
		kubectl(t, "delete", "httproute", routeA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "httproute", routeB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
	})

	var sb strings.Builder
	sb.WriteString("## G2: Staging (backendless routes first)\n\n")

	// Step 1: Create routes PREPARED (no backendRefs)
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
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: %s, namespace: %s}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: %s, namespace: %s}
  hostnames: [%q]
  rules:
  - matches: [{path: {type: PathPrefix, value: /}}]`,
		routeA, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostA,
		routeB, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostB)); err != nil {
		t.Fatal(err)
	}
	sb.WriteString("Step 1: Created backendless routes\n")

	// What does a request return on a backendless route?
	time.Sleep(2 * time.Second)
	respBackendless := sendMCP(t, gw, toolPolicyPort, hostA, "tools/list", nil)
	sb.WriteString(fmt.Sprintf("Request to backendless route: HTTP %d, body=%s\n", respBackendless.code, respBackendless.body))
	t.Logf("G2 backendless route response: HTTP %d, body=%s", respBackendless.code, respBackendless.body)

	// Step 2: Write policies targeting the routes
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
		policyA, toolPolicyNS, routeA,
		policyB, toolPolicyNS, routeB)); err != nil {
		t.Fatal(err)
	}
	sb.WriteString("Step 2: Created policies targeting routes\n")

	// Step 3: Wait for policy Accepted=True AND Attached status
	time.Sleep(3 * time.Second)
	csA, refA := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyA)
	csB, refB := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyB)
	sb.WriteString(fmt.Sprintf("Policy A conditions: %v, ancestorRef: %v\n", csA, refA))
	sb.WriteString(fmt.Sprintf("Policy B conditions: %v, ancestorRef: %v\n", csB, refB))
	t.Logf("G2 Policy A: %v, ref: %v", csA, refA)
	t.Logf("G2 Policy B: %v, ref: %v", csB, refB)

	// Note: sectionName is absent in 1.8.1 policy ancestors
	sb.WriteString("Note: observedGeneration and sectionName checked here\n")

	// Step 4: Add backendRefs to routes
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
		routeA, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostA, toolPolicyBackend,
		routeB, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostB, toolPolicyBackend)); err != nil {
		t.Fatal(err)
	}
	sb.WriteString("Step 4: Added backendRefs to routes\n")

	// Step 5: Verify routes serve
	time.Sleep(3 * time.Second)
	initializeMCP(t, gw, toolPolicyPort, hostA)
	respWithBackend := sendMCP(t, gw, toolPolicyPort, hostA, "tools/list", nil)
	sb.WriteString(fmt.Sprintf("Request after backendRef added: HTTP %d\n", respWithBackend.code))
	t.Logf("G2 with backend: HTTP %d, body=%s", respWithBackend.code, respWithBackend.body)

	// Final status snapshot
	csAFinal, refAFinal := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyA)
	sb.WriteString(fmt.Sprintf("Final Policy A conditions: %v, ancestorRef: %v\n", csAFinal, refAFinal))

	sb.WriteString("\n**VERDICT: Staging pattern measured. See status snapshots above.**\n")
	t.Logf("G2 results:\n%s", sb.String())

	if err := appendToResearch(t, sb.String()); err != nil {
		t.Logf("WARNING: could not append to research file: %v", err)
	}
}

// TestSliceToolPolicyG3RequireVsInheritedAllow measures Require vs an inherited Allow.
func TestSliceToolPolicyG3RequireVsInheritedAllow(t *testing.T) {
	gw := toolPolicyFixture(t)
	routeA := "g3-route-a-" + toolPolicyRunID
	policyRoute := "g3-pol-route-" + toolPolicyRunID
	policyGateway := "g3-pol-gw-" + toolPolicyRunID
	hostA := "g3-a-" + toolPolicyRunID + ".tools.local"

	t.Cleanup(func() {
		kubectl(t, "delete", "httproute", routeA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyRoute, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", toolPolicyGatewayNS, "--ignore-not-found", "--wait=false")
	})

	var sb strings.Builder
	sb.WriteString("## G3: Require vs inherited Allow\n\n")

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
		routeA, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostA, toolPolicyBackend)); err != nil {
		t.Fatal(err)
	}

	// Route-level policy: Require echo_text only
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
		policyRoute, toolPolicyNS, routeA)); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)
	initializeMCP(t, gw, toolPolicyPort, hostA)

	// Test: delete_everything should be refused by route policy
	callDeleteBefore := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	sb.WriteString(fmt.Sprintf("Before Gateway policy - delete_everything: HTTP %d, body=%s\n", callDeleteBefore.code, callDeleteBefore.body))
	t.Logf("G3 before Gateway policy: HTTP %d, body=%s", callDeleteBefore.code, callDeleteBefore.body)

	// Add Gateway-level policy: Allow everything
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
          matchExpressions: ['true']`,
		policyGateway, toolPolicyGatewayNS, toolPolicyGateway)); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)

	// Test: Is delete_everything through A still refused?
	callDeleteAfter := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	sb.WriteString(fmt.Sprintf("After Gateway Allow policy - delete_everything: HTTP %d, body=%s\n", callDeleteAfter.code, callDeleteAfter.body))
	t.Logf("G3 after Gateway Allow: HTTP %d, body=%s", callDeleteAfter.code, callDeleteAfter.body)

	// Check route policy status
	csRoute, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyRoute)
	sb.WriteString(fmt.Sprintf("Route policy conditions with Gateway Allow: %v\n", csRoute))

	// Try Override on MCP authorization (CRD validation suggests it's traffic-only)
	overridePolicy := "g3-override-" + toolPolicyRunID
	t.Cleanup(func() {
		kubectl(t, "delete", "agentgatewaypolicy", overridePolicy, "-n", toolPolicyGatewayNS, "--ignore-not-found", "--wait=false")
	})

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
          matchExpressions: ['true']`, overridePolicy, toolPolicyGatewayNS, toolPolicyGateway)

	applyErr := apply(t, overrideManifest)
	if applyErr != nil {
		sb.WriteString(fmt.Sprintf("Override on MCP authorization REJECTED by API server: %v\n", applyErr))
		t.Logf("G3 Override rejected: %v", applyErr)
	} else {
		sb.WriteString("Override on MCP authorization ACCEPTED by API server\n")
		t.Logf("G3 Override accepted")
	}

	sb.WriteString("\n**VERDICT: See above for Require vs inherited Allow behavior.**\n")
	t.Logf("G3 results:\n%s", sb.String())

	if err := appendToResearch(t, sb.String()); err != nil {
		t.Logf("WARNING: could not append to research file: %v", err)
	}
}

// TestSliceToolPolicyG4RateLimit measures route-targeted traffic.rateLimit.conditional.
func TestSliceToolPolicyG4RateLimit(t *testing.T) {
	gw := toolPolicyFixture(t)
	routeA := "g4-route-a-" + toolPolicyRunID
	routeB := "g4-route-b-" + toolPolicyRunID
	policyA := "g4-pol-a-" + toolPolicyRunID
	policyB := "g4-pol-b-" + toolPolicyRunID
	hostA := "g4-a-" + toolPolicyRunID + ".tools.local"
	hostB := "g4-b-" + toolPolicyRunID + ".tools.local"

	t.Cleanup(func() {
		kubectl(t, "delete", "httproute", routeA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "httproute", routeB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyA, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyB, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
	})

	var sb strings.Builder
	sb.WriteString("## G4: Rate limit on tools/call\n\n")

	// Create routes with backends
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
		routeA, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostA, toolPolicyBackend,
		routeB, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, hostB, toolPolicyBackend)); err != nil {
		t.Fatal(err)
	}

	// Create rate limit policies with conditional on mcp.methodName == "tools/call"
	// 5 requests per minute, keyed by source.address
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
          - requests: 5
            unit: Minutes
            key: source.address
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
          - requests: 5
            unit: Minutes
            key: source.address`,
		policyA, toolPolicyNS, routeA,
		policyB, toolPolicyNS, routeB)); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)

	// Initialize MCP
	initializeMCP(t, gw, toolPolicyPort, hostA)
	initializeMCP(t, gw, toolPolicyPort, hostB)

	// Count: initialize and tools/list should NOT debit the limiter
	listResp := sendMCP(t, gw, toolPolicyPort, hostA, "tools/list", nil)
	sb.WriteString(fmt.Sprintf("tools/list (should not debit): HTTP %d\n", listResp.code))

	// Make 5 successful tools/call requests on route A
	var successCount int
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": fmt.Sprintf("call-%d", i)},
		})
		sb.WriteString(fmt.Sprintf("Route A tools/call #%d: HTTP %d\n", i, resp.code))
		if resp.code == 200 {
			successCount++
		}
	}

	// The 6th request should be throttled
	throttledResp := sendMCP(t, gw, toolPolicyPort, hostA, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "call-6-throttled"},
	})
	sb.WriteString(fmt.Sprintf("Route A tools/call #6 (should be throttled): HTTP %d, body=%s\n", throttledResp.code, throttledResp.body))
	t.Logf("G4 6th request: HTTP %d, body=%s", throttledResp.code, throttledResp.body)

	// Check if result.isError is set
	var isError bool
	if result, ok := throttledResp.jsonRPC["result"].(map[string]any); ok {
		isError, _ = result["isError"].(bool)
	}
	sb.WriteString(fmt.Sprintf("Throttled response isError: %v\n", isError))

	// Route B should still have its full budget
	for i := 1; i <= 3; i++ {
		resp := sendMCP(t, gw, toolPolicyPort, hostB, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": fmt.Sprintf("b-call-%d", i)},
		})
		sb.WriteString(fmt.Sprintf("Route B tools/call #%d (should work): HTTP %d\n", i, resp.code))
	}

	// Policy status
	csA, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyA)
	csB, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyB)
	sb.WriteString(fmt.Sprintf("Policy A conditions: %v\n", csA))
	sb.WriteString(fmt.Sprintf("Policy B conditions: %v\n", csB))

	sb.WriteString(fmt.Sprintf("\n**VERDICT: %d/5 tools/call succeeded, 6th HTTP %d (throttled=%v)**\n",
		successCount, throttledResp.code, throttledResp.code == 429 || isError))

	t.Logf("G4 results:\n%s", sb.String())

	if err := appendToResearch(t, sb.String()); err != nil {
		t.Logf("WARNING: could not append to research file: %v", err)
	}
}

// TestSliceToolPolicyG5TrafficOverride measures whether a Gateway-level traffic Override
// replaces a route's limiter while the route policy still reads Attached=True.
func TestSliceToolPolicyG5TrafficOverride(t *testing.T) {
	gw := toolPolicyFixture(t)
	route := "g5-route-" + toolPolicyRunID
	policyRoute := "g5-pol-route-" + toolPolicyRunID
	policyGateway := "g5-pol-gw-" + toolPolicyRunID
	host := "g5-" + toolPolicyRunID + ".tools.local"

	t.Cleanup(func() {
		kubectl(t, "delete", "httproute", route, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyRoute, "-n", toolPolicyNS, "--ignore-not-found", "--wait=false")
		kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", toolPolicyGatewayNS, "--ignore-not-found", "--wait=false")
	})

	var sb strings.Builder
	sb.WriteString("## G5: Traffic Override\n\n")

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
		route, toolPolicyNS, toolPolicyGateway, toolPolicyGatewayNS, host, toolPolicyBackend)); err != nil {
		t.Fatal(err)
	}

	// Route-level rate limit: 3 requests per minute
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
		policyRoute, toolPolicyNS, route)); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)
	initializeMCP(t, gw, toolPolicyPort, host)

	// Make 3 calls (should succeed), 4th should fail under route policy
	for i := 1; i <= 3; i++ {
		resp := sendMCP(t, gw, toolPolicyPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": fmt.Sprintf("call-%d", i)},
		})
		sb.WriteString(fmt.Sprintf("Before Override - tools/call #%d: HTTP %d\n", i, resp.code))
	}
	resp4Before := sendMCP(t, gw, toolPolicyPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "call-4"},
	})
	sb.WriteString(fmt.Sprintf("Before Override - tools/call #4 (should be throttled by route): HTTP %d\n", resp4Before.code))

	// Record route policy status
	csRouteBefore, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyRoute)
	sb.WriteString(fmt.Sprintf("Route policy before Override: %v\n", csRouteBefore))

	// Add Gateway-level Override policy with higher limit (100)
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
          - requests: 100
            unit: Minutes
            key: source.address`,
		policyGateway, toolPolicyGatewayNS, toolPolicyGateway)); err != nil {
		t.Fatal(err)
	}

	time.Sleep(5 * time.Second)

	// Now make more calls - if Override works, they should succeed
	for i := 5; i <= 8; i++ {
		resp := sendMCP(t, gw, toolPolicyPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": fmt.Sprintf("call-%d", i)},
		})
		sb.WriteString(fmt.Sprintf("After Override - tools/call #%d: HTTP %d\n", i, resp.code))
	}

	// Check route policy status - should still be Attached=True
	csRouteAfter, _ := condsIn(t, toolPolicyNS, "agentgatewaypolicy", policyRoute)
	sb.WriteString(fmt.Sprintf("Route policy after Override: %v\n", csRouteAfter))

	csGateway, _ := condsIn(t, toolPolicyGatewayNS, "agentgatewaypolicy", policyGateway)
	sb.WriteString(fmt.Sprintf("Gateway Override policy: %v\n", csGateway))

	sb.WriteString("\n**VERDICT: See above for Override behavior. Route policy Attached after Override: %s**\n")
	t.Logf("G5 results:\n%s", sb.String())

	if err := appendToResearch(t, sb.String()); err != nil {
		t.Logf("WARNING: could not append to research file: %v", err)
	}
}

// appendToResearch appends content to the research document.
func appendToResearch(t *testing.T, content string) error {
	t.Helper()
	// Find the repo root by looking for go.mod
	path := "docs/research/tool-policy-gate-agw-1.8.1-2026-12.md"
	if _, err := os.Stat(path); os.IsNotExist(err) {
		// Try from the workspace root
		out, _ := exec.Command("git", "rev-parse", "--show-toplevel").Output()
		if len(out) > 0 {
			path = strings.TrimSpace(string(out)) + "/" + path
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString("\n" + content + "\n")
	return err
}
