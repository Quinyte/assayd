// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalsuite"
	"github.com/Quinyte/assayd/internal/revision"
)

const (
	proxyURL             = "http://assayd.assayd-gateway.svc.cluster.local:8081/mcp"
	proxyHost            = "release-mcp.demo.tools.assayd.internal"
	proxyRoute           = "release-mcp-2a2a929681-tools"
	proxyAgentSpec       = `{"runtime":{"image":"ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21","replicas":1,"port":8080,"env":[{"name":"AGENT_NAME","value":"release-mcp"}]},"tools":[{"name":"mcp","backendRef":{"name":"mcp-tools"},"allowedTools":["echo_text"]}],"gates":[{"evalSuiteRef":"echo-suite"}]}`
	proxySuiteSpec       = `{"dataset":{"cases":[{"id":"echo-hello","message":"hello","expect":{"contains":"echo: hello"}}]}}`
	proxyBackendSpec     = `{"mcp":{"sessionRouting":"Stateless","targets":[{"name":"mcpserver","static":{"host":"mcpserver.assayd-gateway.svc.cluster.local","port":8080}}]}}`
	proxyPolicySpec      = `{"targetRefs":[{"group":"gateway.networking.k8s.io","kind":"HTTPRoute","name":"release-mcp-2a2a929681-tools"}],"backend":{"mcp":{"authorization":{"action":"Require","policy":{"matchExpressions":["mcp.tool.name == \"echo_text\""]}}}}}`
	proxyBackendResource = "agentgatewaybackends.agentgateway.dev/mcp-tools"
)

const mcpProxyCases = `  'kubectl '*' auth whoami -o json')
    if [[ "$scenario" == wrong-writer ]]; then printf '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"system:admin"}}}'; else printf '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"floor-admin@example.org","groups":["ignored"]}}}'; fi ;;
  'kubectl '*' -n assayd-system get configmap assayd-tool-attestation --ignore-not-found -o jsonpath={.data.token}')
    [[ -f "$fixture/last-rpc" ]] || exit 67
    if [[ "$scenario" == attestation-never || "$scenario" == witness && ! -f "$fixture/publication-signal" ]]; then : > "$fixture/publication-signal"; else proxy attestation-signal; fi ;;
  'kubectl '*' -n assayd-system get configmap assayd-tool-attestation -o json')
    proxy attestation ;;
  'kubectl '*' -n assayd-system get configmap assayd-tool-attestation -o go-template='*) proxy attestation-current "${@: -1}" ;;
  'kubectl '*' -n assayd-gateway create --dry-run=server -f -')
    /bin/cat > "$fixture/backend-dry"
    if [[ "$scenario" == backend-refused ]]; then proxy leak; fi ;;
  'kubectl '*' -n assayd-gateway create -f - -o json')
    if [[ -f "$fixture/request-client" ]]; then
      /bin/cat > "$fixture/extra-create"
      if [[ -f "$fixture/backend-dry" && ! -f "$fixture/backend-create" ]]; then
        /bin/mv "$fixture/extra-create" "$fixture/backend-create"
        /usr/bin/cmp -s "$fixture/backend-dry" "$fixture/backend-create" || exit 67
        proxy backend
      else
        /bin/mv "$fixture/extra-create" "$fixture/proxy-client"
        proxy client
      fi
      exit $?
    fi
    ;&
  'kubectl '*' -n demo create namespace demo') : ;;
  'kubectl '*' -n demo create -f - -o json')
    if [[ ! -f "$fixture/suite-create" ]]; then
      /bin/cat > "$fixture/suite-create"; proxy suite
    else
      /bin/cat > "$fixture/agent-create"; proxy agent-create
    fi ;;
  'kubectl '*' -n demo wait --for=create namespace/assayd-run-demo --timeout=120s') [[ -f "$fixture/agent-create" ]] ;;
  'kubectl '*' -n demo get namespace/assayd-run-demo -o json') proxy run-namespace ;;
  'kubectl '*' -n assayd-run-demo create -f - -o json')
    /bin/cat > "$fixture/mcp-keys"
    proxy keys ;;
  'kubectl '*' -n demo get agents.assayd.dev/release-mcp -o json') proxy agent ;;
  'kubectl '*' -n assayd-gateway get agentgatewaybackends.agentgateway.dev/mcp-tools -o json') proxy backend ;;
  'kubectl '*' -n assayd-gateway get httproutes.gateway.networking.k8s.io/release-mcp-2a2a929681-tools -o json') proxy route ;;
  'kubectl '*' -n assayd-gateway get agentgatewaypolicies.agentgateway.dev/release-mcp-2a2a929681-tools -o json') proxy policy ;;
  'kubectl '*' -n assayd-gateway get gateways.gateway.networking.k8s.io/assayd -o json') proxy gateway ;;
  'kubectl '*' -n assayd-gateway get service/assayd -o json') proxy service ;;
  'kubectl '*' -n assayd-gateway wait pod/assayd-mcp-proxy --for=condition=Ready --timeout=120s') [[ -f "$fixture/proxy-client" ]] ;;
  'kubectl '*' -n assayd-gateway get pod/assayd-mcp-proxy -o json') proxy client ;;
  'kubectl '*' -n assayd-gateway exec -i pod/assayd-mcp-proxy -c curl -- curl '*)
    while [[ "$1" != -- ]]; do shift; done; shift
    proxy rpc "$@" ;;
`

func mcpProxyStubs(t *testing.T, fixture string) {
	t.Helper()
	mcpDirectStubs(t, fixture)
	path := filepath.Join(fixture, "kubectl")
	stub := string(readMCPTestFile(t, path))
	// Intercept only the additional Gateway-namespace creates after the
	// original three have been handled by the direct fixture.
	start := strings.Index(stub, "  'kubectl '*' -n assayd-gateway create -f - -o json')")
	rest := stub[start:]
	first := strings.Index(rest, "\n") + 1
	cases := mcpProxyCases
	i := strings.Index(cases, "  'kubectl '*' -n assayd-gateway create -f - -o json')")
	j := strings.Index(cases, "  'kubectl '*' -n demo create namespace demo')")
	shared := cases[i:j]
	shared = shared[strings.Index(shared, "\n")+1 : strings.Index(shared, "    ;&")]
	stub = stub[:start] + rest[:first] + shared + rest[first:]
	stub = strings.Replace(stub, "case \"$tool $*\" in\n", `[[ -z "${GH_TOKEN+x}${GITHUB_TOKEN+x}" ]] || exit 64
proxy() { "$(<"$fixture/test-executable")" -test.run='^TestMCPProxyChild$' -- "$fixture" "$cluster" "$@"; }
case "$tool $*" in
`+cases[:i]+cases[j:], 1)
	writeFloorFile(t, path, []byte(stub), 0o700)
}

func TestMCPProxyChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) < i+4 {
		return
	}
	fixture, run, action := os.Args[i+1], os.Args[i+2], os.Args[i+3]
	scenario := string(readMCPTestFile(t, filepath.Join(fixture, "scenario")))
	if action == "rpc" {
		mcpProxyChildRPC(t, fixture, scenario, os.Args[i+4:])
		os.Exit(0)
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(fixture, name)); return err == nil }
	type obj = map[string]any
	object := func(api, kind, ns, name, uid string, gen int) obj {
		return obj{"apiVersion": api, "kind": kind, "metadata": obj{"namespace": ns, "name": name, "uid": uid, "generation": gen}}
	}
	var out obj
	const gwAPI = "gateway.networking.k8s.io/v1"
	const gwNS = "assayd-gateway"
	const agentAPI = "assayd.dev/v1alpha1"
	const proxyAPI = "agentgateway.dev/v1alpha1"
	const gwController = "agentgateway.dev/agentgateway"
	cond := func(typ, reason string, gen int) obj {
		return obj{"type": typ, "status": "True", "reason": reason, "observedGeneration": gen, "lastTransitionTime": "2026-12-14T00:00:00Z", "message": "private-child-output"}
	}
	labels := obj{"assayd.dev/agent": "release-mcp", "assayd.dev/agent-namespace": "demo", "assayd.dev/agent-uid": "agent-uid"}
	parent := obj{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": gwNS, "name": "assayd"}
	checksum := func(s string) string {
		var spec obj
		if json.Unmarshal([]byte(s), &spec) != nil {
			t.Fatal("bad test spec")
		}
		b, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(b))
	}
	switch action {
	case "leak":
		fmt.Fprint(os.Stderr, floorBackendToken, " private-child-output")
		os.Exit(9)
	case "attestation-signal":
		fmt.Print(floorBackendToken)
		os.Exit(0)
	case "attestation-current":
		data := map[string]string{"token": floorBackendToken}
		if scenario == "post-rotated-attestation" && exists("proxy-last-rpc") || scenario == "retry-rotated-attestation" && exists("proxy-route-miss") {
			data["token"] = floorBackendToken[:len(floorBackendToken)-1] + "e"
		}
		if scenario == "pre-pending-attestation" {
			data["lossPending"] = ""
		}
		arg := strings.TrimPrefix(os.Args[i+4], "go-template=")
		project, err := template.New("attestation").Parse(arg)
		if err != nil || project.Execute(os.Stdout, obj{"data": data}) != nil {
			t.Fatal("invalid attestation projection")
		}
		os.Exit(0)
	case "attestation":
		cm := floorBackendCM
		if scenario == "wrong-token-ref" {
			cm = strings.Replace(cm, "assayd-tool-attestation", "other", 1)
		}
		if scenario == "pending-loss" {
			cm = strings.Replace(cm, `"token":`, `"lossPending":"","token":`, 1)
		}
		if scenario == "malformed-token" {
			cm = strings.Replace(cm, floorBackendToken, "invalid-private-value", 1)
		}
		fmt.Print(cm)
		os.Exit(0)
	case "backend":
		out = object(proxyAPI, "AgentgatewayBackend", gwNS, "mcp-tools", "backend-uid", 1)
		token := floorBackendToken
		if scenario == "wrong-backend-token" || scenario == "post-backend-token" && exists("proxy-last-rpc") {
			token = strings.Repeat("a", 63)
		}
		out["metadata"].(obj)["labels"] = obj{"assayd.dev/tool-backend": token}
		out["spec"] = json.RawMessage(proxyBackendSpec)
		if scenario == "wrong-backend-target" {
			out["spec"] = json.RawMessage(strings.Replace(proxyBackendSpec, "8080", "8081", 1))
		}
	case "suite":
		out = object(agentAPI, "EvalSuite", "demo", "echo-suite", "suite-uid", 1)
		out["spec"] = json.RawMessage(proxySuiteSpec)
	case "run-namespace":
		out = object("v1", "Namespace", "", "assayd-run-demo", "operator-run-ns", 0)
		owner := "demo"
		if scenario == "wrong-run-namespace" {
			owner = "foreign"
		}
		out["metadata"].(obj)["labels"] = obj{"assayd.dev/run-namespace": "true", "assayd.dev/agent-namespace": owner}
		out["status"] = obj{"phase": "Active"}
	case "keys":
		if scenario == "key-source-refused" {
			fmt.Fprint(os.Stderr, "private-child-output")
			os.Exit(9)
		}
		out = object("v1", "ConfigMap", "assayd-run-demo", "assayd-mcp-ready-keys", "readiness-key-uid", 0)
	case "agent-create", "agent":
		out = object(agentAPI, "Agent", "demo", "release-mcp", "agent-uid", 1)
		out["spec"] = json.RawMessage(proxyAgentSpec)
		if action == "agent-create" {
			break
		}
		var a assaydv1alpha1.AgentSpec
		var s assaydv1alpha1.EvalSuiteSpec
		if json.Unmarshal([]byte(proxyAgentSpec), &a) != nil || json.Unmarshal([]byte(proxySuiteSpec), &s) != nil {
			t.Fatal("bad test specs")
		}
		rev, suite := revision.MustDigest(a), ""
		suite, err := evalsuite.Digest(s)
		if err != nil {
			t.Fatal(err)
		}
		ready, gate, tool := cond("Ready", "Available", 1), cond("GatesPassed", "EvalPassed", 1), cond("ToolPolicyApplied", "ToolBindingComplete", 1)
		tp := obj{"routeNamespace": gwNS, "routeName": proxyRoute, "routeUID": "route-uid", "policyName": proxyRoute, "policyUID": "policy-uid", "backendName": "mcp-tools", "backendUID": "backend-uid", "servingDigest": rev, "policySpecChecksum": checksum(proxyPolicySpec), "backendSpecChecksum": checksum(proxyBackendSpec), "intentFormat": "v1", "intentChecksum": strings.Repeat("a", 64), "materialName": "tool-intent-fixture"}
		eval := obj{"suite": "echo-suite", "suiteDigest": suite, "revision": rev[:10], "revisionDigest": rev, "verdict": "Passed", "cases": []obj{{"id": "echo-hello", "outcome": "Passed"}}}
		status := obj{"phase": "Ready", "observedGeneration": 1, "activeRevision": rev[:10], "activeRevisionDigest": rev, "eval": eval, "toolPolicy": tp, "conditions": []obj{ready, gate, tool}}
		out["status"] = status
		if !exists("mcp-keys") {
			status["phase"] = "Degraded"
			ready["status"], ready["reason"] = "False", "ApiKeySourceEmpty"
		}
		switch scenario {
		case "agent-replaced":
			out["metadata"].(obj)["uid"] = "unowned"
		case "agent-generation":
			out["metadata"].(obj)["generation"] = 2
		case "agent-deleting":
			out["metadata"].(obj)["deletionTimestamp"] = "2026-12-14T00:00:00Z"
		case "stale-tool-condition":
			tool["observedGeneration"] = 0
		case "stale-agent-status":
			status["observedGeneration"] = 0
		case "not-ready":
			ready["status"] = "False"
		case "gate-not-approved":
			gate["status"] = "False"
		case "wrong-eval":
			eval["suiteDigest"] = strings.Repeat("b", 64)
		case "wrong-revision-name":
			status["activeRevision"], eval["revision"] = "0000000000", "0000000000"
		case "wrong-agent-ref":
			out["spec"] = json.RawMessage(strings.Replace(proxyAgentSpec, "mcp-tools", "different", 1))
		case "wrong-policy-ref":
			tp["policyName"] = "foreign"
		case "wrong-backend-ref":
			tp["backendUID"] = "foreign"
		case "policy-checksum":
			tp["policySpecChecksum"] = strings.Repeat("c", 64)
		case "retry-agent-replaced":
			if exists("proxy-route-miss") {
				out["metadata"].(obj)["uid"] = "unowned"
			}
		case "post-agent-replaced":
			if exists("proxy-last-rpc") {
				out["metadata"].(obj)["uid"] = "unowned"
			}
		case "witness":
			if !exists("agent-observed") {
				status["observedGeneration"] = 0
				writeFloorFile(t, filepath.Join(fixture, "agent-observed"), nil, 0o600)
			}
		}
	case "route":
		out = object(gwAPI, "HTTPRoute", gwNS, proxyRoute, "route-uid", 2)
		out["metadata"].(obj)["labels"] = labels
		p := obj{"group": parent["group"], "kind": "Gateway", "name": "assayd", "namespace": gwNS, "sectionName": "tools"}
		back := obj{"group": "agentgateway.dev", "kind": "AgentgatewayBackend", "name": "mcp-tools", "weight": 1}
		out["spec"] = obj{"parentRefs": []obj{p}, "hostnames": []string{proxyHost}, "rules": []obj{{"matches": []obj{{"path": obj{"type": "PathPrefix", "value": "/"}}}, "backendRefs": []obj{back}}}}
		accepted, resolved := cond("Accepted", "Accepted", 2), cond("ResolvedRefs", "ResolvedRefs", 2)
		report := obj{"parentRef": parent, "controllerName": gwController, "conditions": []obj{accepted, resolved}}
		out["status"] = obj{"parents": []obj{report}}
		switch scenario {
		case "matching-route-status-section":
			parent["sectionName"] = "tools"
		case "matching-route-status-port":
			parent["port"] = 8081
		case "matching-route-status-section-and-port", "wrong-listener", "unexpected-route-spec-port", "wrong-route-backend",
			"no-route-status-parents", "extra-route-status-parent", "wrong-route-status-listener-with-matching-port", "wrong-route-status-port-with-matching-section",
			"stale-route", "refused-route", "wrong-route-controller", "wrong-route-status-gateway", "policy-widened", "wrong-gateway-listener":
			parent["sectionName"], parent["port"] = "tools", 8081
		}
		switch scenario {
		case "wrong-route-version":
			out["apiVersion"] = "gateway.networking.k8s.io/v1beta1"
		case "wrong-route-kind":
			out["kind"] = "GRPCRoute"
		case "unowned-route":
			labels["assayd.dev/agent-uid"] = "foreign"
		case "zero-route-generation":
			out["metadata"].(obj)["generation"] = 0
			accepted["observedGeneration"], resolved["observedGeneration"] = 0, 0
		case "wrong-listener":
			p["sectionName"] = "http"
		case "unexpected-route-spec-port":
			p["port"] = 8081
		case "wrong-route-backend":
			back["name"] = "different"
		case "no-route-status-parents":
			out["status"] = obj{"parents": []obj{}}
		case "extra-route-status-parent":
			out["status"] = obj{"parents": []obj{report, {"parentRef": parent, "controllerName": "other.dev/controller"}}}
		case "wrong-route-status-listener", "wrong-route-status-listener-with-matching-port":
			parent["sectionName"] = "http"
		case "wrong-route-status-port", "wrong-route-status-port-with-matching-section":
			parent["port"] = 8080
		case "wrong-route-status-gateway":
			parent["name"] = "different"
		case "stale-route":
			resolved["observedGeneration"] = 1
		case "refused-route":
			accepted["status"], accepted["reason"] = "False", "UnsupportedValue"
		case "wrong-route-controller":
			report["controllerName"] = "other.dev/controller"
		case "retry-stale-route":
			if exists("proxy-route-miss") {
				resolved["observedGeneration"] = 1
			}
		case "retry-route-generation":
			if exists("proxy-route-miss") {
				out["metadata"].(obj)["generation"] = 3
				accepted["observedGeneration"], resolved["observedGeneration"] = 3, 3
			}
		case "post-route-generation":
			if exists("proxy-last-rpc") {
				out["metadata"].(obj)["generation"] = 3
				accepted["observedGeneration"], resolved["observedGeneration"] = 3, 3
			}
		case "post-route-replaced":
			if exists("proxy-last-rpc") {
				out["metadata"].(obj)["uid"] = "new-route"
			}
		}
	case "policy":
		out = object(proxyAPI, "AgentgatewayPolicy", gwNS, proxyRoute, "policy-uid", 1)
		out["metadata"].(obj)["labels"] = labels
		out["spec"] = json.RawMessage(proxyPolicySpec)
		accepted, attached := cond("Accepted", "Valid", 1), cond("Attached", "Attached", 1)
		out["status"] = obj{"ancestors": []obj{{"ancestorRef": parent, "controllerName": gwController, "conditions": []obj{accepted, attached}}}}
		switch scenario {
		case "policy-unowned":
			labels["assayd.dev/agent-uid"] = "foreign"
		case "policy-widened":
			out["spec"] = json.RawMessage(strings.Replace(proxyPolicySpec, "echo_text", "delete_everything", 1))
		case "policy-stale":
			attached["observedGeneration"] = 0
		case "policy-partial":
			accepted["reason"] = "PartiallyValid"
		case "post-policy-deleting":
			if exists("proxy-last-rpc") {
				out["metadata"].(obj)["deletionTimestamp"] = "2026-12-14T00:00:00Z"
			}
		}
	case "gateway":
		out = object(gwAPI, "Gateway", gwNS, "assayd", "gw-uid", 1)
		tools := obj{"name": "tools", "port": 8081, "protocol": "HTTP", "allowedRoutes": obj{"namespaces": obj{"from": "Same"}}}
		if scenario == "wrong-gateway-listener" {
			tools["port"] = 8082
		}
		out["spec"] = obj{"gatewayClassName": "agentgateway", "listeners": []obj{{"name": "http", "port": 8080, "protocol": "HTTP"}, tools}}
		out["status"] = obj{"conditions": []obj{cond("Programmed", "Programmed", 1)}}
	case "service":
		out = object("v1", "Service", gwNS, "assayd", "gw-svc-uid", 0)
		owner := obj{"apiVersion": gwAPI, "kind": "Gateway", "name": "assayd", "uid": "gw-uid", "controller": true}
		if scenario == "post-gateway-service" && exists("proxy-last-rpc") {
			out["metadata"].(obj)["uid"] = "new-service-uid"
		}
		if scenario == "wrong-gateway-service" {
			owner["uid"] = "foreign"
		}
		out["metadata"].(obj)["ownerReferences"] = []obj{owner}
		out["metadata"].(obj)["labels"] = obj{"gateway.networking.k8s.io/gateway-name": "assayd"}
		port := obj{"name": "listener-8081", "port": 8081, "targetPort": 8081, "protocol": "TCP"}
		if scenario == "wrong-gateway-port-name" {
			port["name"] = "tools"
		}
		if scenario == "wrong-gateway-port" {
			port["targetPort"] = 8080
		}
		out["spec"] = obj{"type": "LoadBalancer", "clusterIP": "10.96.1.20", "selector": obj{"app.kubernetes.io/name": "assayd", "app.kubernetes.io/instance": "assayd", "gateway.networking.k8s.io/gateway-name": "assayd"}, "ports": []obj{port, {"name": "listener-8080", "port": 8080, "targetPort": 8080, "protocol": "TCP"}}}
	case "client":
		out = object("v1", "Pod", gwNS, "assayd-mcp-proxy", "proxy-client-uid", 0)
		out["metadata"].(obj)["labels"] = obj{"assayd.dev/a3-mcp-run": run}
		if scenario == "post-proxy-client-replaced" && exists("proxy-last-rpc") {
			out["metadata"].(obj)["uid"] = "new-client-uid"
		}
		out["spec"] = obj{"nodeName": run + "-control-plane", "dnsPolicy": "ClusterFirst", "automountServiceAccountToken": false, "containers": []obj{{"name": "curl", "image": mcpDirectTestClient, "command": []string{"sleep", "300"}}}}
		out["status"] = obj{"phase": "Running", "conditions": []obj{cond("Ready", "PodReady", 0)}, "containerStatuses": []obj{{"name": "curl", "ready": true, "state": obj{"running": obj{}}}}}
	default:
		t.Fatal("unexpected child action")
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		t.Fatal(err)
	}
	if action == "route" && scenario == "malformed-route" {
		fmt.Print("private-child-output")
	}
	os.Exit(0)
}

func mcpProxyChildRPC(t *testing.T, fixture, scenario string, argv []string) {
	t.Helper()
	if len(argv) < 4 || argv[len(argv)-1] != proxyURL || !slices.Contains(argv, "Host: "+proxyHost) || slices.Contains(argv, "--resolve") || slices.Contains(argv, "--connect-to") {
		t.Fatal("proxy not bound to the reviewed Host and Service")
	}
	var req struct {
		ID, Method string
		Params     struct {
			Name      string
			Arguments struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(argv[len(argv)-2]), &req); err != nil {
		t.Fatal(err)
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`^write-out = "\\\\n(assayd-mcp:[A-Z2-7]+:)%\{http_code\}:%\{exitcode\}:%\{content_type\}"\n$`).FindSubmatch(in)
	if len(match) != 2 {
		t.Fatal("missing private completion format")
	}
	f, err := os.OpenFile(filepath.Join(fixture, "proxy-rpcs"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(f, req.Method, req.Params.Name); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if req.Method == "initialize" && (strings.HasPrefix(scenario, "initial-route-miss") || strings.HasPrefix(scenario, "retry-") || scenario == "persistent-route-miss") {
		path := filepath.Join(fixture, "proxy-route-miss")
		first, err := os.ReadFile(path)
		if os.IsNotExist(err) || scenario == "persistent-route-miss" {
			writeFloorFile(t, path, []byte(req.ID+" "+string(match[1])), 0o600)
			body, trailer := "route not found", string(match[1])+"404:0:text/plain"
			switch scenario {
			case "initial-route-miss-wrong-status":
				trailer = string(match[1]) + "503:0:text/plain"
			case "initial-route-miss-wrong-media":
				trailer += "; charset=utf-8"
			case "initial-route-miss-wrong-body":
				body = "listener not found"
			case "initial-route-miss-newline":
				body += "\n"
			case "initial-route-miss-partial":
				fmt.Print(body)
				return
			case "initial-route-miss-curl-failed":
				trailer = string(match[1]) + "404:18:text/plain"
			case "initial-route-miss-wrong-nonce":
				trailer = "assayd-mcp:NOTTHENONCE:404:0:text/plain"
			}
			fmt.Printf("%s\n%s", body, trailer)
			if scenario == "initial-route-miss-exec-failed" {
				fmt.Fprint(os.Stderr, "private-child-output")
				os.Exit(9)
			}
			return
		}
		old := strings.Fields(string(first))
		if err != nil || len(old) != 2 || req.ID == "" || old[0] == req.ID || old[1] == string(match[1]) {
			t.Fatal("initialize retry must use a fresh RPC ID and completion nonce")
		}
	}
	if scenario == "post-init-route-miss" && req.Method == "tools/list" {
		fmt.Printf("route not found\n%s404:0:text/plain", match[1])
		return
	}
	status, media, result, curlExit := 200, "text/event-stream", "", 0
	switch req.Method {
	case "initialize":
		result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}`
	case "notifications/initialized":
		status, media = 202, ""
	case "tools/list":
		result = `{"tools":[{"name":"echo_text","inputSchema":{"type":"object"}}]}`
	case "tools/call":
		switch req.Params.Name {
		case "echo_text":
			result = fmt.Sprintf(`{"content":[{"type":"text","text":%q}],"isError":false}`, "echo: "+req.Params.Arguments.Text)
		case "delete_everything":
			status, media = 400, "application/json"
			id := req.ID
			if scenario == "wrong-denial-id" {
				id = "other"
			}
			fmt.Printf(`{"jsonrpc":"2.0","id":%q,"error":{"code":-32602,"message":"unknown resource"}}`, id)
			writeFloorFile(t, filepath.Join(fixture, "proxy-last-rpc"), nil, 0o600)
			if scenario == "missing-proxy-trailer" {
				return
			}
		}
	}
	if result != "" {
		fmt.Printf("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%q,\"result\":%s}\n\n", req.ID, result)
	}
	if scenario == "proxy-curl-incomplete" {
		curlExit = 18
	}
	fmt.Printf("\n%s%d:%d:%s", match[1], status, curlExit, media)
}

func TestPublishedFloorMCPProxy(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	tools := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, tools, name)
	}
	compiled := floorInstallRecipes(t, tools)
	var shortAttestation, shortPublication string
	parent := t
	for _, tc := range []struct {
		scenario, failure string
		direct, proxy     int
	}{
		{"witness", "", 5, 5},
		{"matching-route-status-section", "", 5, 5},
		{"matching-route-status-port", "", 5, 5},
		{"matching-route-status-section-and-port", "", 5, 5},
		{"initial-route-miss", "", 5, 6},
		{"initial-route-miss-wrong-status", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-wrong-media", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-wrong-body", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-newline", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-partial", "initialize: missing or oversized HTTP transfer framing", 5, 1},
		{"initial-route-miss-curl-failed", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-wrong-nonce", "initialize: expected completed HTTP 200", 5, 1},
		{"initial-route-miss-exec-failed", "initialize: curl exec failed", 5, 1},
		{"retry-rotated-attestation", "retry-proxy: MCP Backend attestation changed", 5, 1},
		{"retry-agent-replaced", "retry-proxy: unexpected gated MCP Agent binding", 5, 1},
		{"retry-stale-route", "proxied MCP fixture initialize: retry-proxy: MCP tool route: not-converged", 5, 1},
		{"retry-route-generation", "MCP publication identity changed before proxy retry", 5, 1},
		{"retry-pod-replaced", "retry-proxy: fixture Pod identity changed", 5, 1},
		{"post-init-route-miss", "tools/list: expected completed HTTP 200", 5, 3},
		{"persistent-route-miss", "context deadline exceeded", 5, -1},
		{"missing-backend-handoff", "invalid backend_setup", 0, 0},
		{"missing-suite-handoff", "invalid smoke_auth", 0, 0},
		{"wrong-writer", "invalid SelfSubjectReview username", 0, 0},
		{"wrong-runtime", "verify running operator identity", 0, 0},
		{"bad-last-rpc", "direct MCP delete_everything", 5, 0},
		{"attestation-never", "wait for Backend attestation publication: context deadline exceeded", 5, 0},
		{"wrong-token-ref", "invalid attestation ConfigMap", 5, 0},
		{"pending-loss", "lossPending is present", 5, 0},
		{"malformed-token", "missing or malformed token", 5, 0},
		{"backend-refused", "Backend server dry run", 5, 0},
		{"wrong-backend-target", "Backend binding", 5, 0},
		{"wrong-backend-token", "Backend binding", 5, 0},
		{"wrong-run-namespace", "MCP Agent run namespace binding", 5, 0},
		{"key-source-refused", "create MCP readiness key source", 5, 0},
		{"agent-replaced", "Agent binding", 5, 0},
		{"agent-generation", "Agent binding", 5, 0},
		{"agent-deleting", "Agent binding", 5, 0},
		{"stale-tool-condition", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"stale-agent-status", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"not-ready", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"gate-not-approved", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"wrong-eval", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"wrong-revision-name", "wait for current Ready, passed gate and applied MCP ToolPolicy", 5, 0},
		{"wrong-agent-ref", "Agent binding", 5, 0},
		{"wrong-policy-ref", "publication coordinates", 5, 0},
		{"wrong-backend-ref", "publication coordinates", 5, 0},
		{"policy-unowned", "ToolPolicy binding", 5, 0},
		{"policy-widened", "ToolPolicy binding", 5, 0},
		{"policy-stale", "ToolPolicy binding", 5, 0},
		{"policy-partial", "ToolPolicy binding", 5, 0},
		{"policy-checksum", "ToolPolicy binding", 5, 0},
		{"malformed-route", "pre-proxy: MCP tool route: identity-or-labels", 5, 0},
		{"wrong-route-version", "pre-proxy: MCP tool route: identity-or-labels", 5, 0},
		{"wrong-route-kind", "pre-proxy: MCP tool route: identity-or-labels", 5, 0},
		{"unowned-route", "pre-proxy: MCP tool route: identity-or-labels", 5, 0},
		{"zero-route-generation", "pre-proxy: MCP tool route: identity-or-labels", 5, 0},
		{"wrong-listener", "pre-proxy: MCP tool route: expected-spec-mismatch", 5, 0},
		{"unexpected-route-spec-port", "pre-proxy: MCP tool route: expected-spec-mismatch", 5, 0},
		{"wrong-route-backend", "pre-proxy: MCP tool route: expected-spec-mismatch", 5, 0},
		{"no-route-status-parents", "pre-proxy: MCP tool route: status-parent-count", 5, 0},
		{"extra-route-status-parent", "pre-proxy: MCP tool route: status-parent-count", 5, 0},
		{"wrong-route-status-listener", "pre-proxy: MCP tool route: status-parent-scope", 5, 0},
		{"wrong-route-status-listener-with-matching-port", "pre-proxy: MCP tool route: status-parent-scope", 5, 0},
		{"wrong-route-status-port", "pre-proxy: MCP tool route: status-parent-scope", 5, 0},
		{"wrong-route-status-port-with-matching-section", "pre-proxy: MCP tool route: status-parent-scope", 5, 0},
		{"stale-route", "pre-proxy: MCP tool route: not-converged", 5, 0},
		{"refused-route", "pre-proxy: MCP tool route: not-converged", 5, 0},
		{"wrong-route-controller", "pre-proxy: MCP tool route: not-converged", 5, 0},
		{"wrong-route-status-gateway", "pre-proxy: MCP tool route: not-converged", 5, 0},
		{"wrong-gateway-listener", "pre-proxy: unexpected MCP Gateway tools listener", 5, 0},
		{"wrong-gateway-service", "Gateway Service binding", 5, 0},
		{"wrong-gateway-port-name", "Gateway Service binding", 5, 0},
		{"wrong-gateway-port", "Gateway Service binding", 5, 0},
		{"wrong-denial-id", "delete_everything", 5, 5},
		{"missing-proxy-trailer", "transfer framing", 5, 5},
		{"proxy-curl-incomplete", "completed HTTP 200", 5, 1},
		{"post-agent-replaced", "Agent binding", 5, 5},
		{"pre-proxy-service-replaced", "pre-proxy: unexpected MCP Service binding", 5, 0},
		{"post-proxy-pod-replaced", "post-proxy: fixture Pod identity changed", 5, 5},
		{"post-proxy-client-replaced", "MCP client Pod binding", 5, 5},
		{"post-gateway-service", "MCP publication identity changed", 5, 5},
		{"post-route-generation", "MCP publication identity changed", 5, 5},
		{"post-route-replaced", "post-proxy: MCP tool route: identity-or-labels", 5, 5},
		{"post-policy-deleting", "ToolPolicy binding", 5, 5},
		{"pre-pending-attestation", "attestation changed", 5, 0},
		{"post-rotated-attestation", "attestation changed", 5, 5},
		{"post-backend-token", "Backend binding", 5, 5},
		{"cleanup-id-present", "verify absence of MCP fixture node", 5, 5},
		{"broken-receipt", "acknowledge row disposal", 5, 5},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.scenario)
			dir, archive := floorInstallHandoff(t, fixture, tc.scenario, func(m map[string]any) {
				m["path_a"], m["backend_setup"], m["smoke_auth"] = compiled.PathA, compiled.BackendSetup, compiled.SmokeAuth
				if tc.scenario == "missing-backend-handoff" {
					delete(m, "backend_setup")
				}
				if tc.scenario == "missing-suite-handoff" {
					delete(m, "smoke_auth")
				}
			})
			floorInstallStubs(t, fixture, tc.scenario)
			mcpProxyStubs(t, fixture)
			bin := filepath.Join(tools, "release-floor")
			switch {
			case tc.scenario == "persistent-route-miss":
				bin = buildFloorOverlay(parent, "mcp_proxy.go", "15 * time.Second", "1900 * time.Millisecond")
			case tc.scenario == "attestation-never":
				if shortAttestation == "" {
					shortAttestation = buildFloorOverlay(parent, "mcp_proxy.go", "2 * time.Minute\n\tmcpPublicationWindow", "700 * time.Millisecond\n\tmcpPublicationWindow")
				}
				bin = shortAttestation
			case strings.HasPrefix(tc.failure, "wait for current Ready"):
				if shortPublication == "" {
					shortPublication = buildFloorOverlay(parent, "mcp_proxy.go", "5 * time.Minute", "700 * time.Millisecond")
				}
				bin = shortPublication
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "floor-mcp", dir, checkout, socket)
			cmd.Dir = fixture
			cmd.Env = []string{"PATH=" + fixture + string(os.PathListSeparator) + tools, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker, "GH_TOKEN=" + floorBackendToken, "KUBECONFIG=/ambient", "GIT_CONFIG_GLOBAL=/dev/null"}
			if tc.scenario == "broken-receipt" {
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := read.Close(); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = write.Close() }()
				cmd.ExtraFiles = []*os.File{write}
				cmd.Env = append(cmd.Env, "ASSAYD_FLOOR_DISPOSAL_FD=3")
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if tc.failure == "" {
				if err != nil || stderr.Len() != 0 || strings.Count(string(stdout), "PASS a3:") != 1 || !strings.HasSuffix(string(stdout), "PASS a3:floor-mcp\n") ||
					!strings.Contains(string(stdout), "delete_everything=400 (JSON-RPC -32602 unknown resource)") {
					t.Fatalf("expected MCP slice verdict, got %v: %s", err, &stderr)
				}
			} else if err == nil || len(stdout) != 0 || !strings.Contains(stderr.String(), tc.failure) || ctx.Err() != nil {
				t.Fatalf("expected %q, got %v: %s", tc.failure, err, &stderr)
			}
			if strings.Contains(tc.failure, "MCP tool route:") && stderr.String() != "release floor: "+tc.failure+"\n" {
				t.Fatal("route diagnostic must contain only the fixed category")
			}
			if strings.Contains(string(stdout)+stderr.String(), floorBackendToken) || strings.Contains(string(stdout)+stderr.String(), "private-child-output") || strings.Contains(string(stdout)+stderr.String(), "assayd-mcp:") {
				t.Fatal("private data in diagnostic")
			}
			callBytes, _ := os.ReadFile(filepath.Join(fixture, "calls"))
			calls := string(callBytes)
			const proxyExec = "\texec\t-i\tpod/assayd-mcp-proxy\t"
			proxyCalls := strings.Count(calls, proxyExec)
			if strings.Count(calls, "\texec\t-i\tpod/assayd-mcp-direct\t") != tc.direct || tc.proxy >= 0 && proxyCalls != tc.proxy {
				t.Fatal("unexpected number of direct/proxy RPCs")
			}
			if tc.scenario == "persistent-route-miss" {
				// The deadline can kill the last exec after its stub logs the
				// call and before its child records the RPC. Every earlier exec
				// completed, so only that one record may be missing.
				rpcs := string(readMCPTestFile(t, filepath.Join(fixture, "proxy-rpcs")))
				if proxyCalls < 2 || proxyCalls > 4 ||
					rpcs != strings.Repeat("initialize \n", proxyCalls) && rpcs != strings.Repeat("initialize \n", proxyCalls-1) {
					t.Fatalf("persistent 404 must spend one shortened deadline on initialize only: %d execs recorded %q", proxyCalls, rpcs)
				}
			}
			if tc.failure != "" && (strings.Contains(tc.scenario, "route-miss") || strings.HasPrefix(tc.scenario, "retry-")) {
				last := strings.LastIndex(calls, proxyExec)
				if last < 0 || !strings.Contains(calls[last:], "docker\tcontainer\trm\t") || !strings.Contains(calls[last:], "\t--filter\tid=") {
					t.Fatal("failed initialization did not verify node disposal")
				}
			}
			if strings.Contains(calls, floorBackendToken) || strings.Contains(calls, "\tlogs\t") || strings.Contains(calls, "\tdelete\t") {
				t.Fatal("attestation value or logs exposed")
			}
			if strings.HasPrefix(tc.scenario, "missing-") && tc.direct == 0 && calls != "" {
				t.Fatal("invalid handoff reached tools")
			}
			entries, err := os.ReadDir(scratch)
			wantEntries := 0
			if tc.scenario == "cleanup-id-present" || tc.scenario == "broken-receipt" {
				wantEntries = 1
			}
			if err != nil || len(entries) != wantEntries {
				t.Fatal("unexpected scratch custody")
			}
			if tc.direct < 5 || tc.scenario == "bad-last-rpc" {
				if strings.Contains(calls, "\tget\tconfigmap\tassayd-tool-attestation\t") || strings.Contains(calls, "\tcreate\t--dry-run=server\t") {
					t.Fatal("Backend stage ran before a positive direct control")
				}
			}
			if tc.scenario == "backend-refused" {
				if _, err := os.Stat(filepath.Join(fixture, "backend-create")); !os.IsNotExist(err) {
					t.Fatal("dry-run refusal reached Backend create")
				}
			}
			if tc.failure == "" {
				checkMCPProxyWitness(t, fixture, archive, calls, tc.scenario)
			}
		})
	}
}

func checkMCPProxyWitness(t *testing.T, fixture, archive, calls, scenario string) {
	t.Helper()
	const direct = "\texec\t-i\tpod/assayd-mcp-direct\t"
	const proxy = "\texec\t-i\tpod/assayd-mcp-proxy\t"
	ordered := []int{
		strings.Index(calls, "\tauth\twhoami\t"), strings.Index(calls, "\tinstall\tassayd\t"+archive+"\t"),
		strings.Index(calls, "\tnodes\ta3-node\t"), strings.Index(calls, "\timages\timport\t"), strings.LastIndex(calls, direct),
		strings.Index(calls, "\t--ignore-not-found\t-o\tjsonpath={.data.token}"), strings.Index(calls, "\tget\tconfigmap\tassayd-tool-attestation\t-o\tjson"),
		strings.Index(calls, "\tcreate\t--dry-run=server\t-f\t-"), strings.Index(calls, "\tcreate\tnamespace\tdemo\t"),
		strings.Index(calls, "\t-n\tassayd-run-demo\tcreate\t-f\t-\t-o\tjson"), strings.Index(calls, proxy), strings.LastIndex(calls, proxy),
		strings.LastIndex(calls, "\tget\tagents.assayd.dev/release-mcp\t"), strings.Index(calls, "docker\tcontainer\trm\t"), strings.Index(calls, "\t--filter\tid="),
	}
	retried := scenario == "initial-route-miss"
	wantSignals, wantBrackets := 1, 2
	if scenario == "witness" {
		wantSignals = 2
	}
	if retried {
		wantBrackets = 3
	}
	if ordered[0] < 0 || !slices.IsSorted(ordered) || strings.Count(calls, "\tget\tconfigmap\tassayd-tool-attestation\t-o\tjson") != 1 ||
		strings.Count(calls, "\tget\tconfigmap\tassayd-tool-attestation\t--ignore-not-found\t-o\tjsonpath={.data.token}") != wantSignals || strings.Count(calls, "kind\tcreate\tcluster\t") != 1 {
		t.Fatal("wrong ordering or repeated attestation snapshot")
	}
	brackets := []string{calls[ordered[9]:ordered[10]], calls[ordered[11]:ordered[13]]}
	if retried {
		between := calls[ordered[10]+len(proxy) : ordered[11]]
		next := strings.Index(between, proxy)
		if next < 0 {
			t.Fatal("missing initialize retry")
		}
		brackets = append(brackets, between[:next])
	}
	for _, bracket := range brackets {
		for _, read := range []string{"\tget\tconfigmap\tassayd-tool-attestation\t-o\tgo-template=", "\tget\tagents.assayd.dev/release-mcp\t", "\tget\t" + proxyBackendResource + "\t", "\tget\thttproutes.gateway.networking.k8s.io/" + proxyRoute, "\tget\tagentgatewaypolicies.agentgateway.dev/" + proxyRoute, "\tget\tservice/assayd\t", "\tget\tpod/assayd-mcp-proxy\t", "\tget\tservice/mcpserver\t", "\tget\tendpointslices.discovery.k8s.io\t"} {
			if !strings.Contains(bracket, read) {
				t.Fatalf("missing bracket observation %q", read)
			}
		}
	}
	if strings.Count(calls, "\tapply\t-f\t-\t") != 1 || string(readMCPTestFile(t, filepath.Join(fixture, "applied"))) != floorGateway ||
		strings.Count(calls, "\t-n\tassayd-gateway\tcreate\t-f\t-\t-o\tjson\t") != 5 {
		t.Fatal("unexpected Gateway namespace writes")
	}
	var client struct {
		Kind     string
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			Containers []struct{ Name, Image string }
		}
	}
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "proxy-client")), &client) != nil || client.Kind != "Pod" ||
		client.Metadata.Name != "assayd-mcp-proxy" || client.Metadata.Namespace != "assayd-gateway" || len(client.Spec.Containers) != 1 ||
		client.Spec.Containers[0].Name != "curl" || client.Spec.Containers[0].Image != mcpDirectTestClient {
		t.Fatal("unexpected proxy client create")
	}
	if strings.Count(calls, "\tget\tconfigmap\tassayd-tool-attestation\t-o\tgo-template=") != wantBrackets {
		t.Fatal("missing current attestation check at a proxy bracket")
	}
	var keySource struct {
		Kind     string
		Metadata struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Data map[string]string
	}
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "mcp-keys")), &keySource) != nil || keySource.Kind != "ConfigMap" ||
		keySource.Metadata.Name != "assayd-mcp-ready-keys" || keySource.Metadata.Namespace != "assayd-run-demo" || keySource.Metadata.Labels["assayd.dev/api-keys"] != "true" ||
		len(keySource.Data) != 1 || !regexp.MustCompile(`^\{"keyHash":"sha256:[a-f0-9]{64}","metadata":\{"group":"demo"\}\}$`).MatchString(keySource.Data["unused"]) {
		t.Fatal("expected an operator-ready hash-only API-key source, not a bearer credential")
	}
	if strings.Contains(calls, keySource.Data["unused"]) {
		t.Fatal("key source escaped stdin")
	}
	var values, want map[string]any
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "used-values")), &values) != nil || json.Unmarshal([]byte(`{"apiKeyWriters":{"groups":["system:masters","kubeadm:cluster-admins"]},"backendWriters":{"users":["floor-admin@example.org"],"groups":[]}}`), &want) != nil || !reflect.DeepEqual(values["admission"], want) {
		t.Fatal("expanded or wrong chart writers")
	}
	backend := readMCPTestFile(t, filepath.Join(fixture, "backend-create"))
	if !bytes.Equal(backend, readMCPTestFile(t, filepath.Join(fixture, "backend-dry"))) || !bytes.Contains(backend, []byte(floorBackendToken)) {
		t.Fatal("Backend writes not identically attested")
	}
	const sequence = "initialize \nnotifications/initialized \ntools/list \ntools/call echo_text\ntools/call delete_everything\n"
	proxySequence := sequence
	if retried {
		proxySequence = "initialize \n" + sequence
	}
	if string(readMCPTestFile(t, filepath.Join(fixture, "rpc-calls"))) != sequence || string(readMCPTestFile(t, filepath.Join(fixture, "proxy-rpcs"))) != proxySequence {
		t.Fatal("wrong RPC sequences")
	}
	for file, expected := range map[string]struct{ kind, name, spec string }{
		"suite-create": {"EvalSuite", "echo-suite", proxySuiteSpec}, "agent-create": {"Agent", "release-mcp", proxyAgentSpec},
	} {
		var created struct {
			Kind     string
			Metadata struct{ Name, Namespace string }
			Spec     json.RawMessage
		}
		var got, want map[string]any
		if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, file)), &created) != nil || created.Kind != expected.kind || created.Metadata.Name != expected.name || created.Metadata.Namespace != "demo" ||
			json.Unmarshal(created.Spec, &got) != nil || json.Unmarshal([]byte(expected.spec), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong scoped create of %s", file)
		}
	}
}
