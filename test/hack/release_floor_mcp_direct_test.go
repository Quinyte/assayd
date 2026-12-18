// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const mcpDirectCases = `  'helm version --template {{.Version}}')
    if [[ "$scenario" == wrong-helm ]]; then printf v3.19.3; else printf v3.19.4; fi ;;
  'kubectl '*' wait --for=condition=Ready node --all --timeout=90s') : ;;
  'kubectl '*' get --raw /readyz') printf ok ;;
  'kubectl '*' -n assayd-gateway create -f - -o json')
    [[ -f "$fixture/cri-read" && -f "$fixture/used-values" ]] || exit 67
    idx=dep
    if [[ -f "$fixture/request-dep" ]]; then idx=svc; fi
    if [[ -f "$fixture/request-svc" ]]; then idx=client; fi
    [[ ! -f "$fixture/request-$idx" ]] || exit 67
    /bin/cat > "$fixture/request-$idx"
    if [[ "$scenario" == create-refused && "$idx" == svc ]]; then printf 'private-child-output\n' >&2; exit 8; fi
    if [[ "$scenario" == cancel-create-service && "$idx" == svc ]]; then cancel; fi
    if [[ "$scenario" == no-create-uid && "$idx" == dep ]]; then printf '{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"mcpserver","namespace":"assayd-gateway"}}'; exit 0; fi
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" "$idx" ;;
  'kubectl '*' -n assayd-gateway rollout status deployment/mcpserver --timeout=120s')
    [[ -f "$fixture/request-svc" && "$scenario" != not-rolled-out ]] ;;
  'kubectl '*' -n assayd-gateway get deployment/mcpserver -o json')
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" deployment ;;
  'kubectl '*' -n assayd-gateway get pods -l app=mcpserver,assayd.dev/a3-mcp-run='*' -o json')
    [[ "$*" == *"app=mcpserver,assayd.dev/a3-mcp-run=$cluster -o json" ]] || exit 67
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" pods ;;
  'kubectl '*' -n assayd-gateway get replicasets.apps -l app=mcpserver,assayd.dev/a3-mcp-run='*' -o json')
    [[ "$*" == *"app=mcpserver,assayd.dev/a3-mcp-run=$cluster -o json" ]] || exit 67
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" sets ;;
  'kubectl '*' -n assayd-gateway get service/mcpserver -o json')
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" service ;;
  'kubectl '*' -n assayd-gateway get endpointslices.discovery.k8s.io -l kubernetes.io/service-name=mcpserver -o json')
    if [[ "$scenario" == cancel-endpoints ]]; then cancel; fi
    if [[ "$scenario" == endpoint-read-failure ]]; then printf 'private-child-output\n' >&2; exit 8; fi
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" endpoints ;;
  'kubectl '*' -n assayd-gateway wait pod/assayd-mcp-direct --for=condition=Ready --timeout=120s')
    [[ -f "$fixture/request-client" && "$scenario" != client-wait-fails ]] || exit 67
    : > "$fixture/client-ready" ;;
  'kubectl '*' -n assayd-gateway get pod/assayd-mcp-direct -o json')
    "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" client-get ;;
  'kubectl '*' -n assayd-gateway exec -i pod/assayd-mcp-direct -c curl -- curl '*)
    if [[ "$scenario" == cancel-rpc ]]; then cancel; fi
    while [[ "$1" != -- ]]; do shift; done; shift
    exec "$(<"$fixture/test-executable")" -test.run='^TestMCPDirectChild$' -- "$fixture" "$cluster" rpc "$@" ;;
`

func mcpDirectStubs(t *testing.T, fixture string) {
	t.Helper()
	// Combine the existing build/import/custody fixture and the existing Path A
	// install/real release-operator fixture at the subprocess boundary.
	stub := strings.Replace(mcpFixtureTool, `fixture=${0%/*}`, `path=$0
if [[ -L "$path" ]]; then path=$(/usr/bin/readlink "$path"); fi
fixture=${path%/*}`, 1)
	stub = strings.Replace(stub, `[[ "$PWD"`, floorIdentityCases+`[[ "$PWD"`, 1)
	stub = strings.Replace(stub, `case "$tool $*" in`+"\n", `owned_id=$owned
# Keep subprocess race detection, but not a one-second exit delay on every
# invocation of the shared test executable under the bounded CLI deadline.
export GORACE=atexit_sleep_ms=0
if [[ "$tool" == kubectl && "$1" != version ]]; then
  [[ "$1" == --kubeconfig && "$2" == "$KUBECONFIG" && "$3" == --context && "$4" == "kind-$cluster" && "$5" == --request-timeout=* && -s "$KUBECONFIG" ]] || exit 64
fi
if [[ "$tool" == helm && "$1" == --kube-context ]]; then
  [[ "$2" == "kind-$cluster" && -s "$KUBECONFIG" ]] || exit 64
fi
case "$tool $*" in`+"\n"+mcpDirectCases, 1)
	create := floorInstallCases[strings.Index(floorInstallCases, `  'kind create cluster '`):strings.Index(floorInstallCases, `  'docker container port '`)]
	newConfig := create[strings.Index(create, `    ctx="kind-$cluster"`):strings.Index(create, `    : > "$fixture/owned"`)]
	stub = strings.Replace(stub, `    umask 077; printf 'private kind config\n' > "$KUBECONFIG"`+"\n", newConfig, 1)
	stub = strings.Replace(stub, `: > "$fixture/removed" ;;`, `: > "$fixture/removed"
    if [[ "$scenario" == cancel-disposal ]]; then kill -TERM "$PPID"; fi ;;`, 1)
	stub = strings.Replace(stub, `  *) printf 'Unexpected tool call:`, strings.Replace(floorInstallCases, create, "", 1)+`  *) printf 'Unexpected tool call:`, 1)
	// Direct Pod reads use the run selector, not the install fixture's rule.
	for _, tool := range []string{"docker", "kind", "buildctl", "helm", "kubectl"} {
		writeFloorFile(t, filepath.Join(fixture, tool), []byte(stub), 0o700)
	}
}

const mcpDirectTestClient = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
const mcpDirectTestURL = "http://mcpserver.assayd-gateway.svc.cluster.local:8080/mcp"

func TestMCPDirectChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) < i+4 {
		return
	}
	fixture, run, action := os.Args[i+1], os.Args[i+2], os.Args[i+3]
	scenario := string(readMCPTestFile(t, filepath.Join(fixture, "scenario")))
	if action == "rpc" {
		mcpDirectChildRPC(t, fixture, scenario, os.Args[i+4:])
		os.Exit(0)
	}
	seen := func(name string) bool {
		_, err := os.Stat(filepath.Join(fixture, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	phase := "rollout"
	if seen("client-ready") {
		phase = "pre-probe"
	}
	if seen("last-rpc") {
		phase = "post-probe"
	}
	if seen("proxy-client") {
		phase = "pre-proxy"
	}
	if seen("proxy-route-miss") {
		phase = "retry"
	}
	if seen("proxy-last-rpc") {
		phase = "post-proxy"
	}
	var drift string
	if change, ok := strings.CutPrefix(scenario, phase+"-"); ok {
		drift = change
	}
	// For replacements, all of the new objects agree and the new Pod is
	// Ready with the expected image. Only the earlier identity disqualifies it.
	podUID, podIP, svcUID, sliceUID := "pod-uid", "10.244.0.9", "svc-uid", "slice-uid"
	switch drift {
	case "pod-replaced":
		podUID = "replacement-pod"
	case "pod-ip":
		podIP = "10.244.0.10"
	case "service-replaced":
		svcUID = "replacement-svc"
	case "slice-replaced":
		sliceUID = "replacement-slice"
	case "slice-missing-uid":
		sliceUID = ""
	}
	type object = map[string]any
	makeObject := func(version, kind, name, uid string) object {
		return object{"apiVersion": version, "kind": kind, "metadata": object{"name": name, "namespace": "assayd-gateway", "uid": uid}}
	}
	list := func(items ...object) object { return object{"apiVersion": "v1", "kind": "List", "items": items} }
	labels := object{"app": "mcpserver", "assayd.dev/a3-mcp-run": run}
	ref := "localhost/assayd-a3-mcpserver:" + run
	config := string(readMCPTestFile(t, filepath.Join(fixture, "config")))
	container := object{"name": "mcpserver", "image": ref, "imagePullPolicy": "Never"}
	owner := func(version, kind, name, uid string) []object {
		return []object{{"apiVersion": version, "kind": kind, "name": name, "uid": uid, "controller": true}}
	}
	node := run + "-control-plane"
	podSpec := func(c object) object {
		return object{"containers": []object{c}, "nodeName": node, "automountServiceAccountToken": false, "dnsPolicy": "ClusterFirst"}
	}
	ready := func(name, imageID string) object {
		return object{"phase": "Running", "podIP": "10.244.0.9", "conditions": []object{{"type": "Ready", "status": "True"}},
			"containerStatuses": []object{{"name": name, "imageID": imageID, "ready": true, "state": object{"running": object{}}}}}
	}
	var out object
	switch action {
	case "dep", "deployment":
		out = makeObject("apps/v1", "Deployment", "mcpserver", "dep-uid")
		m := out["metadata"].(object)
		m["generation"] = 1
		out["spec"] = object{"replicas": 1, "selector": object{"matchLabels": labels}, "template": object{
			"metadata": object{"labels": labels}, "spec": podSpec(container)}}
		out["status"] = object{"observedGeneration": 1, "updatedReplicas": 1, "readyReplicas": 1, "availableReplicas": 1, "replicas": 1}
		if action == "deployment" && scenario == "deployment-replaced" {
			m["uid"] = "foreign-dep"
		}
		if action == "deployment" && scenario == "deployment-stale" {
			out["status"].(object)["observedGeneration"] = 0
		}
	case "svc", "service":
		out = makeObject("v1", "Service", "mcpserver", svcUID)
		port := object{"name": "mcp", "protocol": "TCP", "port": 8080, "targetPort": 8080, "appProtocol": "agentgateway.dev/mcp"}
		spec := object{"selector": labels, "ports": []object{port}, "type": "ClusterIP", "clusterIP": "10.96.1.8"}
		if action == "service" {
			switch scenario {
			case "wrong-app-protocol":
				port["appProtocol"] = "http"
			case "wrong-selector":
				spec["selector"] = object{"app": "mcpserver"}
			case "wrong-target-port":
				port["targetPort"] = 8081
			case "publish-unready":
				spec["publishNotReadyAddresses"] = true
			case "headless":
				spec["clusterIP"] = "None"
			case "service-replaced":
				out["metadata"].(object)["uid"] = "other-svc"
			}
		}
		switch drift {
		case "app-protocol":
			port["appProtocol"] = "http"
		case "selector":
			spec["selector"] = object{"app": "mcpserver"}
		case "service-ip":
			spec["clusterIP"] = "10.96.1.9"
		}
		out["spec"] = spec
	case "pods":
		pod := makeObject("v1", "Pod", "mcpserver-91-abcd", podUID)
		m := pod["metadata"].(object)
		m["labels"], m["ownerReferences"] = labels, owner("apps/v1", "ReplicaSet", "mcpserver-91", "set-uid")
		spec, status := podSpec(container), ready("mcpserver", config)
		pod["spec"], pod["status"] = spec, status
		status["podIP"] = podIP
		if drift == "runtime-swapped" {
			status["containerStatuses"].([]object)[0]["imageID"] = string(readMCPTestFile(t, filepath.Join(fixture, "manifest")))
		}
		switch scenario {
		case "wrong-runtime-id":
			status["containerStatuses"].([]object)[0]["imageID"] = string(readMCPTestFile(t, filepath.Join(fixture, "manifest")))
		case "wrong-runtime-ref":
			container["image"] = "localhost/assayd-a3-mcpserver:other"
		case "pull-fallback":
			container["imagePullPolicy"] = "IfNotPresent"
		case "entrypoint-override":
			container["command"] = []string{"/unexpected"}
		case "wrong-node":
			spec["nodeName"] = "foreign-node"
		case "pod-unready":
			status["conditions"] = []object{{"type": "Ready", "status": "False"}}
		case "container-stopped":
			status["containerStatuses"].([]object)[0]["state"] = object{"terminated": object{}}
		case "foreign-pod":
			m["ownerReferences"] = owner("apps/v1", "ReplicaSet", "mcpserver-91", "foreign-set")
		}
		out = list(pod)
		if scenario == "two-pods" {
			out = list(pod, pod)
		}
	case "sets":
		set := makeObject("apps/v1", "ReplicaSet", "mcpserver-91", "set-uid")
		uid := "dep-uid"
		if scenario == "foreign-set" {
			uid = "foreign-dep"
		}
		set["metadata"].(object)["ownerReferences"] = owner("apps/v1", "Deployment", "mcpserver", uid)
		out = list(set)
	case "endpoints":
		slice := makeObject("discovery.k8s.io/v1", "EndpointSlice", "mcpserver-efghi", sliceUID)
		m := slice["metadata"].(object)
		m["labels"] = object{"kubernetes.io/service-name": "mcpserver", "endpointslice.kubernetes.io/managed-by": "endpointslice-controller.k8s.io"}
		m["ownerReferences"] = owner("v1", "Service", "mcpserver", svcUID)
		port := object{"name": "mcp", "port": 8080, "protocol": "TCP", "appProtocol": "agentgateway.dev/mcp"}
		conditions := object{"ready": true, "serving": true, "terminating": false}
		ref := object{"kind": "Pod", "name": "mcpserver-91-abcd", "namespace": "assayd-gateway", "uid": podUID}
		endpoint := object{"addresses": []string{podIP}, "targetRef": ref, "conditions": conditions, "nodeName": node}
		slice["addressType"], slice["ports"], slice["endpoints"] = "IPv4", []object{port}, []object{endpoint}
		switch drift {
		case "endpoint-unready":
			conditions["ready"] = false
		case "slice-owner":
			m["ownerReferences"] = owner("v1", "Service", "mcpserver", "foreign-svc")
		}
		switch scenario {
		case "wrong-slice-owner":
			m["ownerReferences"] = owner("v1", "Service", "mcpserver", "foreign-svc")
		case "wrong-slice-manager":
			m["labels"].(object)["endpointslice.kubernetes.io/managed-by"] = "other"
		case "wrong-slice-protocol":
			port["appProtocol"] = "http"
		case "foreign-endpoint-pod":
			ref["uid"] = "foreign-pod"
		case "wrong-endpoint-ip":
			endpoint["addresses"] = []string{"10.244.0.8"}
		case "extra-endpoint":
			slice["endpoints"] = []object{endpoint, endpoint}
		case "not-serving":
			conditions["serving"] = false
		case "endpoint-terminating":
			conditions["terminating"] = true
		case "no-ready-endpoint":
			conditions["ready"] = false
		case "no-endpoint", "endpoint-converges":
			prior := filepath.Join(fixture, "endpoint-seen")
			if _, err := os.Stat(prior); scenario == "no-endpoint" || os.IsNotExist(err) {
				slice["endpoints"] = []object{}
				writeFloorFile(t, prior, nil, 0o600)
			}
		}
		out = list(slice)
	case "client", "client-get":
		out = makeObject("v1", "Pod", "assayd-mcp-direct", "client-uid")
		image := mcpDirectTestClient
		if action == "client-get" && scenario == "wrong-client-image" {
			image = "curlimages/curl:8.11.1"
		}
		m := out["metadata"].(object)
		m["labels"] = object{"assayd.dev/a3-mcp-run": run}
		if action == "client-get" && scenario == "wrong-client-uid" {
			m["uid"] = "other-client"
		}
		out["spec"] = podSpec(object{"name": "curl", "image": image, "command": []string{"sleep", "300"}})
		out["status"] = ready("curl", mcpDirectTestClient)
	default:
		t.Fatalf("bad action %q", action)
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func mcpDirectChildRPC(t *testing.T, fixture, scenario string, args []string) {
	t.Helper()
	if len(args) < 4 || args[0] != "curl" || args[len(args)-2] == "" || args[len(args)-1] != mcpDirectTestURL || slices.Contains(args, "--resolve") || slices.Contains(args, "--connect-to") {
		t.Fatal("direct RPC not bound to the Service URL")
	}
	var request struct {
		Method string `json:"method"`
		ID     string `json:"id"`
		Params struct {
			Name      string `json:"name"`
			Arguments struct{ Text string }
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(args[len(args)-2]), &request); err != nil {
		t.Fatal(err)
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`^write-out = "\\\\n(assayd-mcp:[A-Z2-7]+:)%\{http_code\}:%\{exitcode\}:%\{content_type\}"\n$`).FindSubmatch(input)
	if len(match) != 2 || strings.Contains(strings.Join(args, " "), string(match[1])) {
		t.Fatal("no private curl write-out marker on stdin")
	}
	log, err := os.OpenFile(filepath.Join(fixture, "rpc-calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(log, "%s %s\n", request.Method, request.Params.Name); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	var result string
	code, contentType, exitCode := 200, "application/json", 0
	switch request.Method {
	case "initialize":
		result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":false}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}`
	case "notifications/initialized":
		code, contentType = 202, ""
	case "tools/list":
		result = `{"tools":[{"name":"echo_text","inputSchema":{"type":"object"}},{"name":"delete_everything","inputSchema":{"type":"object"}}]}`
	case "tools/call":
		text := "echo: " + request.Params.Arguments.Text
		if request.Params.Name == "delete_everything" {
			text = "deleted nothing, as promised"
			if scenario == "bad-last-rpc" {
				text = "private-child-output"
			}
		}
		result = fmt.Sprintf(`{"content":[{"type":"text","text":%q}],"isError":false}`, text)
	default:
		t.Fatalf("unexpected MCP method %q", request.Method)
	}
	if code != 202 {
		fmt.Printf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, request.ID, result)
	}
	if scenario == "lost-trailer" {
		return
	}
	if scenario == "wrong-route-response" {
		code = 404
	}
	if scenario == "curl-incomplete" {
		exitCode = 18
	}
	fmt.Printf("\n%s%d:%d:%s", match[1], code, exitCode, contentType)
	if scenario == "exec-transport" {
		fmt.Fprint(os.Stderr, "private-child-output")
		os.Exit(7)
	}
	if request.Method == "tools/call" && request.Params.Name == "delete_everything" {
		writeFloorFile(t, filepath.Join(fixture, "last-rpc"), nil, 0o600)
	}
}

func TestPublishedFloorMCPDirect(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	tools := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, tools, name)
	}
	compiled := floorInstallRecipes(t, tools)
	parent := t
	var shortTool string
	for _, tc := range []struct {
		name, diagnostic string
		rpcs             int
		retained         bool
	}{
		{"witness", "", 5, false},
		{"endpoint-converges", "", 5, false},
		{"bad-handoff", "invalid Path A", 0, false},
		{"wrong-helm", "expected Helm v3.19.4", 0, false},
		{"wrong-kubectl", "expected kubectl v1.33.13", 0, false},
		{"wrong-context", "kind kubeconfig does not bind", 0, false},
		{"wrong-version", "expected Kubernetes v1.33.7", 0, false},
		{"wrong-runtime", "verify running operator identity", 0, false},
		{"drift-Dockerfile", "reviewed fixture hash", 0, false},
		{"cri-wrong-id", "imported MCP fixture CRI identity", 0, false},
		{"cancel-build", "build MCP fixture: context canceled", 0, true},
		{"cancel-import", "import MCP fixture: context canceled", 0, false},
		{"no-create-uid", "MCP Deployment creation receipt", 0, false},
		{"create-refused", "create MCP Service", 0, false},
		{"cancel-create-service", "create MCP Service: context canceled", 0, false},
		{"not-rolled-out", "roll out MCP Deployment", 0, false},
		{"deployment-replaced", "MCP Deployment binding", 0, false},
		{"deployment-stale", "MCP Deployment binding", 0, false},
		{"wrong-runtime-id", "MCP fixture Pod runtime binding", 0, false},
		{"wrong-runtime-ref", "MCP fixture Pod runtime binding", 0, false},
		{"wrong-node", "MCP fixture Pod runtime binding", 0, false},
		{"pod-unready", "MCP fixture Pod runtime binding", 0, false},
		{"container-stopped", "MCP fixture Pod runtime binding", 0, false},
		{"pull-fallback", "MCP fixture Pod runtime binding", 0, false},
		{"entrypoint-override", "MCP fixture Pod runtime binding", 0, false},
		{"foreign-pod", "MCP fixture ownership chain", 0, false},
		{"foreign-set", "MCP fixture ownership chain", 0, false},
		{"two-pods", "MCP fixture Pod runtime binding", 0, false},
		{"wrong-app-protocol", "MCP Service binding", 0, false},
		{"wrong-selector", "MCP Service binding", 0, false},
		{"wrong-target-port", "MCP Service binding", 0, false},
		{"publish-unready", "MCP Service binding", 0, false},
		{"headless", "MCP Service binding", 0, false},
		{"service-replaced", "MCP Service binding", 0, false},
		{"wrong-slice-owner", "MCP EndpointSlice binding", 0, false},
		{"wrong-slice-manager", "MCP EndpointSlice binding", 0, false},
		{"wrong-slice-protocol", "MCP EndpointSlice binding", 0, false},
		{"foreign-endpoint-pod", "MCP EndpointSlice binding", 0, false},
		{"wrong-endpoint-ip", "MCP EndpointSlice binding", 0, false},
		{"extra-endpoint", "MCP EndpointSlice binding", 0, false},
		{"not-serving", "wait for ready MCP EndpointSlice: context deadline exceeded", 0, false},
		{"endpoint-terminating", "MCP EndpointSlice binding", 0, false},
		{"no-endpoint", "wait for ready MCP EndpointSlice: context deadline exceeded", 0, false},
		{"no-ready-endpoint", "wait for ready MCP EndpointSlice: context deadline exceeded", 0, false},
		{"endpoint-read-failure", "read MCP EndpointSlices: exit status 8", 0, false},
		{"cancel-endpoints", "context canceled", 0, false},
		{"client-wait-fails", "wait for Ready MCP client Pod", 0, false},
		{"wrong-client-image", "MCP client Pod binding", 0, false},
		{"wrong-client-uid", "MCP client Pod binding", 0, false},
		{"pre-probe-pod-replaced", "pre-probe MCP binding: fixture Pod identity changed", 0, false},
		{"pre-probe-service-replaced", "pre-probe MCP binding: unexpected MCP Service binding", 0, false},
		{"pre-probe-runtime-swapped", "pre-probe MCP binding: unexpected MCP fixture Pod runtime binding", 0, false},
		{"post-probe-pod-replaced", "post-probe MCP binding: fixture Pod identity changed", 5, false},
		{"post-probe-pod-ip", "post-probe MCP binding: fixture Pod identity changed", 5, false},
		{"post-probe-runtime-swapped", "post-probe MCP binding: unexpected MCP fixture Pod runtime binding", 5, false},
		{"post-probe-service-replaced", "post-probe MCP binding: unexpected MCP Service binding", 5, false},
		{"post-probe-service-ip", "post-probe MCP binding: fixture Service ClusterIP changed", 5, false},
		{"post-probe-selector", "post-probe MCP binding: unexpected MCP Service binding", 5, false},
		{"post-probe-app-protocol", "post-probe MCP binding: unexpected MCP Service binding", 5, false},
		{"post-probe-slice-replaced", "post-probe MCP binding: ready EndpointSlice identity changed", 5, false},
		{"post-probe-slice-missing-uid", "post-probe MCP binding: unexpected MCP EndpointSlice binding", 5, false},
		{"post-probe-slice-owner", "post-probe MCP binding: unexpected MCP EndpointSlice binding", 5, false},
		{"post-probe-endpoint-unready", "post-probe MCP binding: expected ready EndpointSlice", 5, false},
		{"lost-trailer", "missing or oversized HTTP transfer framing", 1, false},
		{"exec-transport", "curl exec failed", 1, false},
		{"curl-incomplete", "expected completed HTTP 200 application/json", 1, false},
		{"wrong-route-response", "expected completed HTTP 200 application/json", 1, false},
		{"bad-last-rpc", "direct MCP delete_everything: invalid JSON-RPC response", 5, false},
		{"cancel-rpc", "context canceled", 1, false},
		{"cancel-disposal", "context canceled", 5, false},
		{"cleanup-error", "delete owned kind cluster", 5, true},
		{"cleanup-label-error", "verify cleanup of owned kind cluster", 5, true},
		{"cleanup-id-present", "verify absence of MCP fixture node", 5, true},
		{"broken-receipt", "acknowledge row disposal", 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.name)
			dir, archive := floorInstallHandoff(t, fixture, tc.name, func(m map[string]any) {
				m["path_a"] = compiled.PathA
				if tc.name == "bad-handoff" {
					delete(m, "path_a")
				}
			})
			floorInstallStubs(t, fixture, tc.name)
			mcpDirectStubs(t, fixture)
			bin := filepath.Join(tools, "release-floor")
			if tc.name == "no-endpoint" || tc.name == "no-ready-endpoint" || tc.name == "not-serving" {
				if shortTool == "" {
					shortTool = buildFloorOverlay(parent, "mcp_direct.go", "mcpEndpointTimeout = 2 * time.Minute", "mcpEndpointTimeout = 900 * time.Millisecond")
				}
				bin = shortTool
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "floor-mcp-direct", dir, checkout, socket)
			cmd.Dir = fixture
			cmd.Env = []string{"PATH=" + fixture + string(os.PathListSeparator) + tools, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker,
				"HOME=/ambient", "KUBECONFIG=/ambient", "HTTPS_PROXY=ambient", "GIT_CONFIG_GLOBAL=/dev/null"}
			if tc.name == "broken-receipt" {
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
			if tc.diagnostic == "" {
				if err != nil || stderr.Len() != 0 || !strings.HasSuffix(string(stdout), "PASS a3:floor-mcp-direct\n") ||
					strings.Count(string(stdout), "PASS a3:") != 1 ||
					!strings.Contains(string(stdout), "appProtocol=agentgateway.dev/mcp; one ready EndpointSlice target matched fixture imageID="+string(readMCPTestFile(t, filepath.Join(fixture, "config")))+" before and after RPCs") ||
					!strings.Contains(string(stdout), "direct MCP "+mcpDirectTestURL+": initialize=200 initialized=202 tools/list=200 (echo_text, delete_everything) echo_text=200 (fresh echo) delete_everything=200 (deleted nothing, as promised)") {
					t.Fatalf("expected direct-only evidence: %v\nstdout: %s\nstderr: %s", err, stdout, &stderr)
				}
			} else if err == nil || len(stdout) != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("expected refusal %q: %v\nstdout: %s\nstderr: %s\ncalls:\n%s", tc.diagnostic, err, stdout, &stderr, readMCPTestFile(t, filepath.Join(fixture, "calls")))
			}
			if strings.Contains(string(stdout)+stderr.String(), "private-child-output") || strings.Contains(string(stdout)+stderr.String(), "assayd-mcp:") || ctx.Err() != nil {
				t.Fatalf("unexpected diagnostic or deadline: %v\n%s\n%s", ctx.Err(), stdout, &stderr)
			}
			calls := string(readMCPTestFile(t, filepath.Join(fixture, "calls")))
			if got := strings.Count(calls, "\texec\t-i\tpod/assayd-mcp-direct\t"); got != tc.rpcs {
				t.Fatalf("expected %d direct exec calls, got %d\n%s", tc.rpcs, got, calls)
			}
			for _, forbidden := range []string{"port-forward", "httproute", "tool-attestation", "whoami", "kind\tdelete", "kind\tload", "docker\timage"} {
				if strings.Contains(calls, forbidden) {
					t.Fatalf("forbidden call %s\n%s", forbidden, calls)
				}
			}
			if tc.name == "bad-handoff" && calls != "" {
				t.Fatal("invalid handoff reached tools")
			}
			entries, err := os.ReadDir(scratch)
			if err != nil || (len(entries) == 1) != tc.retained || len(entries) > 1 {
				t.Fatalf("scratch custody: retained=%v, want %v, err=%v", entries, tc.retained, err)
			}
			if tc.retained {
				owned := filepath.Join(scratch, entries[0].Name())
				for _, file := range []string{"mcp-build-inputs.json", "mcp-fixture.oci.tar"} {
					if info, err := os.Stat(filepath.Join(owned, file)); err != nil || info.Mode().Perm() != 0o600 {
						t.Fatalf("retained row lost %s: %v", file, err)
					}
				}
				if tc.name != "cancel-build" && len(readMCPTestFile(t, filepath.Join(owned, "owner-token"))) == 0 {
					t.Fatal("retained row lost its kind bind token")
				}
			}
			if tc.diagnostic == "" {
				checkMCPDirectWitness(t, fixture, archive, calls)
			}
			if (strings.HasPrefix(tc.name, "cancel-") && tc.name != "cancel-build") ||
				strings.HasPrefix(tc.name, "pre-probe-") || strings.HasPrefix(tc.name, "post-probe-") {
				removed := strings.Index(calls, "docker\tcontainer\trm\t")
				labelAbsent := strings.LastIndex(calls, "\t--filter\tlabel=io.x-k8s.kind.cluster=")
				if removed < 0 || labelAbsent <= removed || strings.Index(calls, "\t--filter\tid=") <= labelAbsent {
					t.Fatalf("failure did not dispose the owned node and prove label and ID absence:\n%s", calls)
				}
			}
		})
	}
}

func checkMCPDirectWitness(t *testing.T, fixture, archive, calls string) {
	t.Helper()
	const sequence = "initialize \nnotifications/initialized \ntools/list \ntools/call echo_text\ntools/call delete_everything\n"
	if got := string(readMCPTestFile(t, filepath.Join(fixture, "rpc-calls"))); got != sequence {
		t.Fatalf("wrong direct sequence: %s", got)
	}
	create := strings.Index(calls, "kind\tcreate\tcluster\t")
	build := strings.Index(calls, "\tbuild\t")
	install := strings.Index(calls, "\tinstall\tassayd\t"+archive+"\t")
	identity := strings.Index(calls, "\tnodes\ta3-node\t")
	imported := strings.Index(calls, "\timages\timport\t")
	cri := strings.Index(calls, "\tinspecti\t")
	deployment := strings.Index(calls, "\t-n\tassayd-gateway\tcreate\t-f\t-\t-o\tjson\t")
	const execRPC = "\texec\t-i\tpod/assayd-mcp-direct\t"
	endpoints := strings.Index(calls, "\tget\tendpointslices.discovery.k8s.io\t")
	client := strings.Index(calls, "\tget\tpod/assayd-mcp-direct\t")
	rpc := strings.Index(calls, execRPC)
	lastRPC := strings.LastIndex(calls, execRPC)
	rm := strings.Index(calls, "docker\tcontainer\trm\t")
	absent := strings.Index(calls, "\t--filter\tid=")
	if build < 0 || !slices.IsSorted([]int{build, create, install, identity, imported, cri, deployment, endpoints, client, rpc, lastRPC, rm, absent}) ||
		strings.Count(calls, "kind\tcreate\tcluster\t") != 1 || strings.Count(calls, "\tbuild\t") != 1 || strings.Count(calls, "\timages\timport\t") != 1 ||
		strings.Count(calls, "\t-n\tassayd-gateway\tcreate\t-f\t-\t-o\tjson\t") != 3 {
		t.Fatalf("wrong same-cluster composition or disposal order:\n%s", calls)
	}
	for _, observation := range []struct{ phase, trace string }{
		{"pre-probe", calls[client:rpc]}, {"post-probe", calls[lastRPC:rm]},
	} {
		for _, read := range []string{"\tget\tpods\t-l\tapp=mcpserver,", "\tget\tservice/mcpserver\t", "\tget\tendpointslices.discovery.k8s.io\t"} {
			if !strings.Contains(observation.trace, read) {
				t.Fatalf("missing %s binding read %q:\n%s", observation.phase, read, calls)
			}
		}
	}
	line, _, _ := strings.Cut(calls[create:], "\n")
	createArgs := strings.Split(line, "\t")
	run, kube := createArgs[4], createArgs[6]
	wantInstall := strings.Join([]string{"helm", "--kube-context", "kind-" + run, "install", "assayd", archive,
		"-n", "default", "-f", filepath.Join(filepath.Dir(kube), "values.yaml"), "--timeout", "5m", "\n"}, "\t")
	if !strings.Contains(calls, wantInstall) {
		t.Fatalf("did not run the exact typed install against the owned context:\n%s", calls)
	}
	for file, fields := range map[string][]string{
		"request-dep": {`"kind":"Deployment"`, `"name":"mcpserver"`, `"namespace":"assayd-gateway"`, `"replicas":1`,
			`"app":"mcpserver"`, `"assayd.dev/a3-mcp-run":"` + run + `"`, `"image":"localhost/assayd-a3-mcpserver:` + run + `"`, `"imagePullPolicy":"Never"`, `"path":"/healthz"`, `"containerPort":8080`, `"automountServiceAccountToken":false`},
		"request-svc": {`"kind":"Service"`, `"name":"mcpserver"`, `"namespace":"assayd-gateway"`, `"selector":{"app":"mcpserver","assayd.dev/a3-mcp-run":"` + run + `"}`, `"type":"ClusterIP"`, `"appProtocol":"agentgateway.dev/mcp"`, `"targetPort":8080`},
		"request-client": {`"kind":"Pod"`, `"name":"assayd-mcp-direct"`, `"namespace":"assayd-gateway"`, `"image":"` + mcpDirectTestClient + `"`,
			`"automountServiceAccountToken":false`, `"command":["sleep","300"]`},
	} {
		data := string(readMCPTestFile(t, filepath.Join(fixture, file)))
		for _, field := range fields {
			if !strings.Contains(data, field) {
				t.Fatalf("created %s missing %s:\n%s", file, field, data)
			}
		}
	}
}
