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
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Quinyte/assayd/internal/controller"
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
	tpCurlPod3      = "conf-tp-curl3"
	tpCurlPod4      = "conf-tp-curl4"
	tpCurlPod5      = "conf-tp-curl5"
	tpCurlImage     = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
	tpPort          = 8080
	tpRefusalCode   = -32602 // JSON-RPC error code for unknown resource
	tpRefusalMsg    = "unknown resource"
	tpRateLimitText = "rate limit exceeded"
)

// tpRunID keeps each run's objects apart.
var tpRunID = strconv.FormatInt(time.Now().Unix()%100000, 36)

// tpProvenanceOnce ensures provenance is logged exactly once.
var tpProvenanceOnce sync.Once

// logProvenance logs git rev-parse HEAD and git status --porcelain.
// This establishes what code ran.
func logProvenance(t *testing.T) {
	t.Helper()
	table := t // Use the calling test's logger
	table.Logf("=== PROVENANCE ===")

	// Log HEAD commit
	head, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		table.Logf("git rev-parse HEAD: error: %v", err)
	} else {
		table.Logf("git rev-parse HEAD: %s", strings.TrimSpace(string(head)))
	}

	// Log dirty state (must be empty for a clean run)
	status, err := exec.Command("git", "status", "--porcelain").Output()
	if err != nil {
		table.Logf("git status --porcelain: error: %v", err)
	} else if len(strings.TrimSpace(string(status))) > 0 {
		table.Logf("git status --porcelain: DIRTY\n%s", status)
	} else {
		table.Logf("git status --porcelain: (clean)")
	}
}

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

// sendMCPNotificationFrom sends a JSON-RPC notification (no id field) from a specific pod.
func sendMCPNotificationFrom(t *testing.T, pod, gw string, port int, host, method string, params any) mcpResp {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "method": method}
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
	return resp
}

// sendMCPNotification sends a JSON-RPC notification (no id field) from the first curl pod.
func sendMCPNotification(t *testing.T, gw string, port int, host, method string, params any) mcpResp {
	return sendMCPNotificationFrom(t, tpCurlPod, gw, port, host, method, params)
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

// requireValidInitialize asserts a valid initialize response with expected shape.
func requireValidInitialize(t *testing.T, resp mcpResp, context string) {
	t.Helper()
	if resp.code != 200 {
		t.Fatalf("%s: initialize expected HTTP 200, got %d: %s", context, resp.code, resp.body)
	}
	res, ok := resp.jsonRPC["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s: initialize has no result: %s", context, resp.body)
	}
	if _, ok := res["protocolVersion"].(string); !ok {
		t.Fatalf("%s: initialize result missing protocolVersion: %s", context, resp.body)
	}
	if _, ok := res["capabilities"].(map[string]any); !ok {
		t.Fatalf("%s: initialize result missing capabilities: %s", context, resp.body)
	}
	if _, ok := res["serverInfo"].(map[string]any); !ok {
		t.Fatalf("%s: initialize result missing serverInfo: %s", context, resp.body)
	}
}

// requireValidToolsList asserts a valid tools/list response with non-empty tools.
func requireValidToolsList(t *testing.T, resp mcpResp, context string) {
	t.Helper()
	if resp.code != 200 {
		t.Fatalf("%s: tools/list expected HTTP 200, got %d: %s", context, resp.code, resp.body)
	}
	res, ok := resp.jsonRPC["result"].(map[string]any)
	if !ok {
		t.Fatalf("%s: tools/list has no result: %s", context, resp.body)
	}
	tools, ok := res["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("%s: tools/list result has no tools: %s", context, resp.body)
	}
}

// requireNotification202Empty asserts HTTP 202 with empty body.
func requireNotification202Empty(t *testing.T, resp mcpResp, context string) {
	t.Helper()
	if resp.code != 202 {
		t.Fatalf("%s: notifications/initialized expected HTTP 202, got %d: %s", context, resp.code, resp.body)
	}
	trimmed := strings.TrimSpace(resp.body)
	if trimmed != "" {
		t.Fatalf("%s: notifications/initialized expected empty body, got %q", context, resp.body)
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

// readRouteReportStrictTP reads the route's status for the specified Gateway,
// with STRICT identity checks: parent group, kind, and controller name.
// This is the strict variant used only by the tool policy gate.
func readRouteReportStrictTP(t *testing.T, route string) (map[string]ancestorCondition, int64, string) {
	t.Helper()
	out, err := kubectl(t, "get", "httproute", route, "-n", tpGatewayNS, "-o", "json")
	if err != nil {
		return nil, 0, fmt.Sprintf("read route %s/%s: %s", tpGatewayNS, route, out)
	}
	var obj struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Status struct {
			Parents []struct {
				ControllerName string `json:"controllerName"`
				ParentRef      struct {
					Group     *string `json:"group"`
					Kind      *string `json:"kind"`
					Name      string  `json:"name"`
					Namespace *string `json:"namespace"`
				} `json:"parentRef"`
				Conditions []struct {
					Type, Status, Reason, Message string
					ObservedGeneration            int64 `json:"observedGeneration"`
				} `json:"conditions"`
			} `json:"parents"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		return nil, 0, fmt.Sprintf("parse route %s/%s: %v", tpGatewayNS, route, err)
	}
	for _, p := range obj.Status.Parents {
		pns := tpGatewayNS
		if p.ParentRef.Namespace != nil {
			pns = *p.ParentRef.Namespace
		}
		// STRICT: check group, kind, and controller name
		pGroup := "gateway.networking.k8s.io"
		if p.ParentRef.Group != nil {
			pGroup = *p.ParentRef.Group
		}
		pKind := "Gateway"
		if p.ParentRef.Kind != nil {
			pKind = *p.ParentRef.Kind
		}
		if p.ControllerName != controller.AgentgatewayControllerName ||
			pGroup != "gateway.networking.k8s.io" || pKind != "Gateway" ||
			p.ParentRef.Name != tpGateway || pns != tpGatewayNS {
			continue
		}
		got := map[string]ancestorCondition{}
		for _, c := range p.Conditions {
			if c.ObservedGeneration != obj.Metadata.Generation {
				return nil, 0, fmt.Sprintf("the Gateway's entry on route %s/%s reports %s at generation "+
					"%d, and the route is at %d; this case may not rest on a stale route report",
					tpGatewayNS, route, c.Type, c.ObservedGeneration, obj.Metadata.Generation)
			}
			got[c.Type] = ancestorCondition{Status: c.Status, Reason: c.Reason, Message: c.Message,
				ObservedGeneration: c.ObservedGeneration}
		}
		return got, obj.Metadata.Generation, ""
	}
	return nil, 0, fmt.Sprintf("route %s/%s carries no status.parents entry from %s for Gateway %s/%s "+
		"with group gateway.networking.k8s.io and kind Gateway",
		tpGatewayNS, route, controller.AgentgatewayControllerName, tpGatewayNS, tpGateway)
}

// requireRouteAcceptedCurrentTP requires the route's status to show Accepted=True
// reason Accepted and ResolvedRefs=True at the route's current generation, with
// STRICT identity checks (parent group, kind, controller name).
func requireRouteAcceptedCurrentTP(t *testing.T, route, context string) {
	t.Helper()
	conds, gen, problem := readRouteReportStrictTP(t, route)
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

// readPolicyReportStrictTP reads the policy's status for the specified Gateway,
// with STRICT identity checks: controller name on the ancestor.
// This is the strict variant used only by the tool policy gate.
func readPolicyReportStrictTP(t *testing.T, policy string) (ancestorReport, string, bool) {
	t.Helper()
	out, err := kubectl(t, "get", "agentgatewaypolicy", policy, "-n", tpGatewayNS, "-o", "json")
	if err != nil {
		return ancestorReport{}, fmt.Sprintf("kubectl get failed: %s", tail(out, 2)), false
	}
	var obj struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Status struct {
			Ancestors []struct {
				AncestorRef struct {
					Group, Kind, Name, Namespace string
				} `json:"ancestorRef"`
				ControllerName string `json:"controllerName"`
				Conditions     []struct {
					Type, Status, Reason, Message string
					ObservedGeneration            int64 `json:"observedGeneration"`
				} `json:"conditions"`
			} `json:"ancestors"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		return ancestorReport{}, fmt.Sprintf("the policy's JSON did not parse: %v", err), false
	}
	if len(obj.Status.Ancestors) == 0 {
		return ancestorReport{}, "the policy carries no ancestor at all", false
	}
	chosen := -1
	for i, a := range obj.Status.Ancestors {
		r := a.AncestorRef
		if r.Group == "agentgateway.dev" && r.Name == "StatusSummary" {
			// The synthetic ancestor is internal; controllerName is not checked.
			chosen = i
			break
		}
		// STRICT: check controller name on the real Gateway ancestor.
		if r.Group == "gateway.networking.k8s.io" && r.Kind == "Gateway" &&
			r.Name == tpGateway && r.Namespace == tpGatewayNS &&
			a.ControllerName == controller.AgentgatewayControllerName {
			chosen = i
		}
	}
	if chosen < 0 {
		return ancestorReport{}, fmt.Sprintf(
			"none of the policy's %d ancestors is the synthetic one or Gateway %s/%s with controller %s",
			len(obj.Status.Ancestors), tpGatewayNS, tpGateway, controller.AgentgatewayControllerName), false
	}
	a := obj.Status.Ancestors[chosen]
	rep := ancestorReport{
		Group: a.AncestorRef.Group, Kind: a.AncestorRef.Kind,
		Name: a.AncestorRef.Name, Namespace: a.AncestorRef.Namespace,
		Conds: map[string]ancestorCondition{},
	}
	stale := []string{}
	for _, c := range a.Conditions {
		rep.Conds[c.Type] = ancestorCondition{
			Status: c.Status, Reason: c.Reason, Message: c.Message,
			ObservedGeneration: c.ObservedGeneration,
		}
		if c.ObservedGeneration != obj.Metadata.Generation {
			stale = append(stale, fmt.Sprintf("%s at gen %d", c.Type, c.ObservedGeneration))
		}
	}
	raw := fmt.Sprintf("policy at gen %d: %s", obj.Metadata.Generation, rep)
	if len(stale) > 0 {
		return rep, raw + fmt.Sprintf("; REJECTED as not current: %s while the policy is at %d",
			strings.Join(stale, ", "), obj.Metadata.Generation), false
	}
	return rep, raw, true
}

// requirePolicyConvergedCurrentTP requires the policy's status to show Accepted=True
// reason Valid and Attached=True at the policy's current generation, with STRICT
// controller name check on the ancestor.
func requirePolicyConvergedCurrentTP(t *testing.T, policy, context string) {
	t.Helper()
	rep, raw, current := readPolicyReportStrictTP(t, policy)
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

	// Log the agentgateway controller name being checked
	t.Logf("Controller name: %s", controller.AgentgatewayControllerName)
}

// tpFixture sets up the shared fixture for all tool policy tests.
func tpFixture(t *testing.T) string {
	t.Helper()

	// Log provenance exactly once across all tests
	tableT := t // capture the calling test's t for provenance
	tpProvenanceOnce.Do(func() { logProvenance(tableT) })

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
	// NOTE: static.port is REQUIRED (schema evidence from vendored CRD).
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

	// Deploy curl Pods for traffic (five sources for G4/G5 bucket isolation)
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
		tpCurlPod2, tpGatewayNS, tpCurlImage,
		tpCurlPod3, tpGatewayNS, tpCurlImage,
		tpCurlPod4, tpGatewayNS, tpCurlImage,
		tpCurlPod5, tpGatewayNS, tpCurlImage)); err != nil {
		t.Fatal(err)
	}

	// Wait for Gateway, MCP server, and all curl pods
	for _, args := range [][]string{
		{"wait", "--for=condition=Programmed", "gateway/" + tpGateway, "-n", tpGatewayNS, "--timeout=300s"},
		{"rollout", "status", "deploy/" + tpGateway, "-n", tpGatewayNS, "--timeout=600s"},
		{"rollout", "status", "deploy/" + tpMcpServerDep, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod2, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod3, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod4, "-n", tpGatewayNS, "--timeout=300s"},
		{"wait", "--for=condition=Ready", "pod/" + tpCurlPod5, "-n", tpGatewayNS, "--timeout=300s"},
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

	requirePolicyConvergedCurrentTP(t, policyA, "policy A")
	requirePolicyConvergedCurrentTP(t, policyB, "policy B")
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

	// Read backendless route's status: require EXACT, CURRENT tuple with identity checks
	requireRouteAcceptedCurrentTP(t, route, "backendless route before policy")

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
	requirePolicyConvergedCurrentTP(t, policy, "policy on backendless route before publish")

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

	// Step 5: Check filtering on the FIRST successful tools/list (no extra sleep).
	// If the first success is unfiltered, record it and wait for eventual filtering.
	waitForMCP(t, gw, tpPort, host, 2*time.Minute)

	firstList := sendMCP(t, gw, tpPort, host, "tools/list", nil)
	firstNames := toolNames(firstList)
	t.Logf("FIRST tools/list after backend added: %v", firstNames)

	if len(firstNames) == 0 {
		t.Errorf("FIRST tools/list should be non-empty")
	}

	// Record whether first response was already filtered
	firstFiltered := !firstNames["delete_everything"] && firstNames["echo_text"]
	if firstFiltered {
		t.Logf("FIRST tools/list was already filtered")
	} else {
		t.Logf("FIRST tools/list was NOT filtered; checking eventual filtering...")
		// Wait for eventual consistency
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			listCheck := sendMCP(t, gw, tpPort, host, "tools/list", nil)
			names := toolNames(listCheck)
			if !names["delete_everything"] && names["echo_text"] {
				t.Logf("EVENTUALLY filtered: %v", names)
				break
			}
			time.Sleep(2 * time.Second)
		}
		// Final check
		finalList := sendMCP(t, gw, tpPort, host, "tools/list", nil)
		finalNames := toolNames(finalList)
		t.Logf("FINAL tools/list: %v", finalNames)
		if finalNames["delete_everything"] {
			t.Errorf("After staging, policy should eventually filter delete_everything: %v", finalNames)
		}
		if !finalNames["echo_text"] {
			t.Errorf("After staging, echo_text should be visible: %v", finalNames)
		}
	}
}

// TestSliceToolPolicyG3RequireVsInheritedAllow measures Require vs an inherited Allow.
// Gateway Allow admits delete_everything, route Require admits only echo_text.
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

	// Baseline: control route allows delete_everything before any policy
	callDeleteCtrlBaseline := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route BASELINE (no policy), delete_everything: HTTP %d, body=%s",
		callDeleteCtrlBaseline.code, callDeleteCtrlBaseline.body)
	requireSuccess(t, callDeleteCtrlBaseline, "deleted nothing", "control route baseline should succeed")

	// Baseline: test route allows delete_everything before any policy
	callDeleteTestBaseline := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route BASELINE (no policy), delete_everything: HTTP %d, body=%s",
		callDeleteTestBaseline.code, callDeleteTestBaseline.body)
	requireSuccess(t, callDeleteTestBaseline, "deleted nothing", "test route baseline should succeed")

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

	requirePolicyConvergedCurrentTP(t, policyRoute, "route policy")
	time.Sleep(5 * time.Second)

	// Before Gateway Allow: control route allows BOTH tools (no policy)
	callDeleteCtrlBefore := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route BEFORE Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteCtrlBefore.code, callDeleteCtrlBefore.body)
	requireSuccess(t, callDeleteCtrlBefore, "deleted nothing", "control route before Allow: delete_everything should succeed")

	// Control route: echo_text SUCCEEDS BEFORE Gateway Allow (observed transition point)
	callEchoCtrlBefore := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route BEFORE Gateway Allow, echo_text: HTTP %d, body=%s",
		callEchoCtrlBefore.code, callEchoCtrlBefore.body)
	requireSuccess(t, callEchoCtrlBefore, "echo:", "control route before Allow: echo_text should succeed")

	// Test route: delete_everything should be REFUSED by route Require
	callDeleteTestBeforeAllow := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route BEFORE Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteTestBeforeAllow.code, callDeleteTestBeforeAllow.body)
	requireRefusal(t, callDeleteTestBeforeAllow, "test route: Require should refuse delete_everything")

	// Add Gateway-level Allow policy that admits ONLY delete_everything
	// This is DIFFERENT from the route Require (which admits only echo_text)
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
          matchExpressions: ['mcp.tool.name == "delete_everything"']`,
		policyGateway, tpGatewayNS, tpGateway)); err != nil {
		t.Fatal(err)
	}

	requirePolicyConvergedCurrentTP(t, policyGateway, "Gateway Allow policy")
	time.Sleep(5 * time.Second)

	// (a) Control route: Gateway Allow is LIVE - delete_everything SUCCEEDS
	var callDeleteCtrlAfter mcpResp
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		callDeleteCtrlAfter = sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
			"name": "delete_everything", "arguments": map[string]any{"text": "test"},
		})
		if callDeleteCtrlAfter.code == 200 {
			break
		}
		time.Sleep(3 * time.Second)
	}
	t.Logf("Control route AFTER Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteCtrlAfter.code, callDeleteCtrlAfter.body)
	requireSuccess(t, callDeleteCtrlAfter, "deleted nothing", "control route: Gateway Allow should permit delete_everything")

	// Control route: echo_text should be REFUSED (Gateway Allow excludes it)
	callEchoCtrlAfter := sendMCP(t, gw, tpPort, hostCtrl, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Control route AFTER Gateway Allow, echo_text: HTTP %d, body=%s", callEchoCtrlAfter.code, callEchoCtrlAfter.body)
	requireRefusal(t, callEchoCtrlAfter, "control route: Gateway Allow should refuse echo_text")

	// (b) Test route: delete_everything REFUSED (Require admits only echo_text; Gateway Allow admits only delete_everything - no overlap)
	callDeleteTestAfter := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "delete_everything", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route AFTER Gateway Allow, delete_everything: HTTP %d, body=%s",
		callDeleteTestAfter.code, callDeleteTestAfter.body)
	requireRefusal(t, callDeleteTestAfter, "test route: Require still refuses delete_everything (not in Require)")

	// Test route: echo_text should also be REFUSED (Gateway Allow excludes it)
	callEchoTestAfter := sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "test"},
	})
	t.Logf("Test route AFTER Gateway Allow, echo_text: HTTP %d, body=%s", callEchoTestAfter.code, callEchoTestAfter.body)
	requireRefusal(t, callEchoTestAfter, "test route: Gateway Allow excludes echo_text")

	// (c) MUTATION: Remove the test route's Require policy
	t.Log("Mutation: removing test route's Require policy")
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyRoute, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete route policy: %v", err)
	}
	time.Sleep(5 * time.Second)

	// After mutation: delete_everything SUCCEEDS on test route (only Gateway Allow remains)
	var callDeleteTestMutation mcpResp
	deadline = time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		callDeleteTestMutation = sendMCP(t, gw, tpPort, hostTest, "tools/call", map[string]any{
			"name": "delete_everything", "arguments": map[string]any{"text": "test"},
		})
		if callDeleteTestMutation.code == 200 {
			res, _ := callDeleteTestMutation.jsonRPC["result"].(map[string]any)
			if isErr, _ := res["isError"].(bool); !isErr {
				break
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Logf("Test route AFTER mutation (Require removed), delete_everything: HTTP %d, body=%s",
		callDeleteTestMutation.code, callDeleteTestMutation.body)
	requireSuccess(t, callDeleteTestMutation, "deleted nothing", "mutation: delete_everything should succeed on test route")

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
		requirePolicyConvergedCurrentTP(t, policyName, "rate limit policy")
		time.Sleep(3 * time.Second)
		return
	}

	// --- Phase 1: MCP setup under active limiter, then 5+throttle ---
	t.Log("Phase 1: MCP setup under active limiter")
	hostP1 := tpHost("g4-p1")
	_, _ = createLimitedRoute("p1", hostP1, 5)

	// MCP setup: initialize - assert valid result shape
	initResp := sendMCP(t, gw, tpPort, hostP1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "conformance", "version": "0"},
	})
	t.Logf("initialize: HTTP %d, body=%s", initResp.code, initResp.body)
	requireValidInitialize(t, initResp, "Phase 1 fresh bucket")

	// MCP setup: notifications/initialized - assert HTTP 202 empty body
	notifyResp := sendMCPNotification(t, gw, tpPort, hostP1, "notifications/initialized", nil)
	t.Logf("notifications/initialized: HTTP %d, body=%q", notifyResp.code, notifyResp.body)
	requireNotification202Empty(t, notifyResp, "Phase 1 fresh bucket")

	// MCP setup: tools/list - assert valid result with tools
	listResp := sendMCP(t, gw, tpPort, hostP1, "tools/list", nil)
	t.Logf("tools/list: HTTP %d", listResp.code)
	requireValidToolsList(t, listResp, "Phase 1 fresh bucket")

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

	// initialize on exhausted bucket - assert valid result shape
	initExhausted := sendMCP(t, gw, tpPort, hostP1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "conformance", "version": "0"},
	})
	t.Logf("initialize on exhausted: HTTP %d, body=%s", initExhausted.code, initExhausted.body)
	requireValidInitialize(t, initExhausted, "Phase 1b exhausted bucket")

	// notifications/initialized on exhausted bucket - assert HTTP 202 empty body
	notifyExhausted := sendMCPNotification(t, gw, tpPort, hostP1, "notifications/initialized", nil)
	t.Logf("notifications/initialized on exhausted: HTTP %d, body=%q", notifyExhausted.code, notifyExhausted.body)
	requireNotification202Empty(t, notifyExhausted, "Phase 1b exhausted bucket")

	// tools/list on exhausted bucket - assert valid result with tools
	listExhausted := sendMCP(t, gw, tpPort, hostP1, "tools/list", nil)
	t.Logf("tools/list on exhausted: HTTP %d", listExhausted.code)
	requireValidToolsList(t, listExhausted, "Phase 1b exhausted bucket")

	// tools/call should still be throttled
	callExhausted := sendMCP(t, gw, tpPort, hostP1, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "exhausted"},
	})
	t.Logf("tools/call on exhausted: HTTP %d, body=%s", callExhausted.code, callExhausted.body)
	requireThrottle(t, callExhausted, "tools/call on exhausted bucket should still throttle")

	// --- Phase 2: Exhaust A first (creation order: A then B) ---
	// This trial exhausts the FIRST-created route first.
	t.Log("Phase 2: Exhaust A first (creation order: A then B)")
	hostA1 := tpHost("g4-p2a-a")
	hostB1 := tpHost("g4-p2a-b")

	// Create A first
	_, _ = createLimitedRoute("p2a-a", hostA1, 5)
	// Then create B
	_, _ = createLimitedRoute("p2a-b", hostB1, 5)

	// Exhaust A first (the FIRST-created route)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostA1, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "a1"},
		})
		t.Logf("Exhaust A first: Route A call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Exhaust A first: Route A call #%d should succeed", i))
	}
	throttleA1 := sendMCP(t, gw, tpPort, hostA1, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "a1"},
	})
	t.Logf("Exhaust A first: Route A #6 (throttle): HTTP %d, body=%s", throttleA1.code, throttleA1.body)
	requireThrottle(t, throttleA1, "Exhaust A first: Route A #6 should be throttled")

	// B still has full budget (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostB1, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "b1"},
		})
		t.Logf("Exhaust A first: Route B call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Exhaust A first: Route B call #%d should succeed (A exhausted, B independent)", i))
	}
	throttleB1 := sendMCP(t, gw, tpPort, hostB1, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "b1"},
	})
	t.Logf("Exhaust A first: Route B #6 (throttle): HTTP %d, body=%s", throttleB1.code, throttleB1.body)
	requireThrottle(t, throttleB1, "Exhaust A first: Route B #6 should be throttled")

	// --- Phase 3: Exhaust B first (creation order same: A then B) ---
	// This trial exhausts the SECOND-created route first.
	t.Log("Phase 3: Exhaust B first (creation order: A then B)")
	hostA2 := tpHost("g4-p3-a")
	hostB2 := tpHost("g4-p3-b")

	// Create A first (same order as Phase 2)
	_, _ = createLimitedRoute("p3-a", hostA2, 5)
	// Then create B
	_, _ = createLimitedRoute("p3-b", hostB2, 5)

	// Exhaust B first (the SECOND-created route)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostB2, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "b2"},
		})
		t.Logf("Exhaust B first: Route B call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Exhaust B first: Route B call #%d should succeed", i))
	}
	throttleB2 := sendMCP(t, gw, tpPort, hostB2, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "b2"},
	})
	t.Logf("Exhaust B first: Route B #6 (throttle): HTTP %d, body=%s", throttleB2.code, throttleB2.body)
	requireThrottle(t, throttleB2, "Exhaust B first: Route B #6 should be throttled")

	// A still has full budget (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCP(t, gw, tpPort, hostA2, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "a2"},
		})
		t.Logf("Exhaust B first: Route A call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Exhaust B first: Route A call #%d should succeed (B exhausted, A independent)", i))
	}
	throttleA2 := sendMCP(t, gw, tpPort, hostA2, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "a2"},
	})
	t.Logf("Exhaust B first: Route A #6 (throttle): HTTP %d, body=%s", throttleA2.code, throttleA2.body)
	requireThrottle(t, throttleA2, "Exhaust B first: Route A #6 should be throttled")

	// --- Phase 4: Second source Pod has own bucket ---
	t.Log("Phase 4: Second source Pod has own bucket")
	hostP4 := tpHost("g4-p4")
	_, _ = createLimitedRoute("p4", hostP4, 5)

	// Exhaust Pod 1's bucket (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCPFrom(t, tpCurlPod, gw, tpPort, hostP4, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "pod1"},
		})
		t.Logf("Pod 1 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Pod 1 call #%d should succeed", i))
	}
	throttlePod1 := sendMCPFrom(t, tpCurlPod, gw, tpPort, hostP4, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "pod1"},
	})
	t.Logf("Pod 1 #6 (throttle): HTTP %d, body=%s", throttlePod1.code, throttlePod1.body)
	requireThrottle(t, throttlePod1, "Pod 1 #6 should be throttled")

	// Pod 2 gets independent bucket (5 successes + throttle)
	for i := 1; i <= 5; i++ {
		resp := sendMCPFrom(t, tpCurlPod2, gw, tpPort, hostP4, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "pod2"},
		})
		t.Logf("Pod 2 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Pod 2 call #%d should succeed (independent bucket)", i))
	}
	throttlePod2 := sendMCPFrom(t, tpCurlPod2, gw, tpPort, hostP4, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "pod2"},
	})
	t.Logf("Pod 2 #6 (throttle): HTTP %d, body=%s", throttlePod2.code, throttlePod2.body)
	requireThrottle(t, throttlePod2, "Pod 2 #6 should be throttled")

	// --- Phase 5: Control with 100 requests (6 all succeed) ---
	t.Log("Phase 5: Control with high limit")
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
// Uses the SAME route and ORIGINAL policy throughout with fresh client sources per phase.
func TestSliceToolPolicyG5TrafficOverride(t *testing.T) {
	gw := tpFixture(t)

	route := "g5-route-" + tpRunID
	policyRoute := "g5-pol-route-" + tpRunID
	policyGateway := "g5-pol-gw-" + tpRunID
	host := tpHost("g5")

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

	// Create ORIGINAL route policy with limit 3 (keep throughout all phases)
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

	requirePolicyConvergedCurrentTP(t, policyRoute, "route policy initial")
	time.Sleep(3 * time.Second)

	// --- Phase 1: Route limit 3, using Pod 1 ---
	t.Log("Phase 1: Route limit 3 (Pod 1)")

	// 3 succeed, 4th throttled
	for i := 1; i <= 3; i++ {
		resp := sendMCPFrom(t, tpCurlPod, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p1"},
		})
		t.Logf("Phase 1 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 1 call #%d should succeed", i))
	}
	throttleP1 := sendMCPFrom(t, tpCurlPod, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p1"},
	})
	t.Logf("Phase 1 #4 (throttle): HTTP %d, body=%s", throttleP1.code, throttleP1.body)
	requireThrottle(t, throttleP1, "Phase 1 #4 should be throttled")

	// Check route policy is Attached=True at current generation
	rep1, raw1, current1 := readPolicyReportStrictTP(t, policyRoute)
	t.Logf("Route policy phase 1: %s", raw1)
	if !current1 {
		t.Errorf("Route policy status is not current in phase 1")
	}
	if rep1.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should be Attached=True in phase 1")
	}

	// --- Phase 2: Gateway Override limit 5, using Pod 2 (fresh bucket) ---
	t.Log("Phase 2: Gateway Override limit 5 (Pod 2 for fresh bucket)")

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

	requirePolicyConvergedCurrentTP(t, policyGateway, "Gateway Override policy")
	time.Sleep(5 * time.Second)

	// 5 calls should succeed using Pod 2 (Override replaces route limit)
	for i := 1; i <= 5; i++ {
		resp := sendMCPFrom(t, tpCurlPod2, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p2"},
		})
		t.Logf("Phase 2 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 2 call #%d should succeed (Override active)", i))
	}
	throttleP2 := sendMCPFrom(t, tpCurlPod2, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p2"},
	})
	t.Logf("Phase 2 #6 (throttle): HTTP %d, body=%s", throttleP2.code, throttleP2.body)
	requireThrottle(t, throttleP2, "Phase 2 #6 should be throttled at Override limit 5")

	// ORIGINAL route policy still Attached=True at current generation
	rep2, raw2, current2 := readPolicyReportStrictTP(t, policyRoute)
	t.Logf("Route policy phase 2: %s", raw2)
	if !current2 {
		t.Errorf("Route policy status is not current in phase 2")
	}
	if rep2.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should still be Attached=True with Override")
	}

	// --- Phase 3: Remove Override, route limit resumes, using Pod 3 (fresh bucket) ---
	t.Log("Phase 3: Remove Override (Pod 3 for fresh bucket)")
	if _, err := kubectl(t, "delete", "agentgatewaypolicy", policyGateway, "-n", tpGatewayNS, "--wait=true"); err != nil {
		t.Fatalf("failed to delete Gateway Override: %v", err)
	}
	time.Sleep(5 * time.Second)

	// Route limit 3 resumes using Pod 3: 3 succeed, 4th throttled
	for i := 1; i <= 3; i++ {
		resp := sendMCPFrom(t, tpCurlPod3, gw, tpPort, host, "tools/call", map[string]any{
			"name": "echo_text", "arguments": map[string]any{"text": "p3"},
		})
		t.Logf("Phase 3 call #%d: HTTP %d, body=%s", i, resp.code, resp.body)
		requireSuccess(t, resp, "echo:", fmt.Sprintf("Phase 3 call #%d should succeed", i))
	}
	throttleP3 := sendMCPFrom(t, tpCurlPod3, gw, tpPort, host, "tools/call", map[string]any{
		"name": "echo_text", "arguments": map[string]any{"text": "p3"},
	})
	t.Logf("Phase 3 #4 (throttle): HTTP %d, body=%s", throttleP3.code, throttleP3.body)
	requireThrottle(t, throttleP3, "Phase 3 #4 should be throttled (Override removed)")

	// ORIGINAL route policy still Attached=True at current generation
	rep3, raw3, current3 := readPolicyReportStrictTP(t, policyRoute)
	t.Logf("Route policy phase 3: %s", raw3)
	if !current3 {
		t.Errorf("Route policy status is not current in phase 3")
	}
	if rep3.Conds["Attached"].Status != "True" {
		t.Errorf("Route policy should be Attached=True after Override removed")
	}
}
