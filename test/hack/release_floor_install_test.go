// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

const floorGateway = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: assayd
  namespace: assayd-gateway
spec:
  gatewayClassName: agentgateway
  listeners:
  - name: http
    port: 8080
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            assayd.dev/run-namespace: "true"
  - name: tools
    port: 8081
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
`

func floorSetup() []map[string]any {
	const ctx = "{CONTEXT}"
	steps := []map[string]any{}
	for _, argv := range [][]string{
		{"kubectl", "--context", ctx, "apply", "-f", "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml"},
		{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway-crds", "oci://ghcr.io/agentgateway/charts/agentgateway-crds", "--version", "1.8.1", "-n", "agentgateway", "--create-namespace"},
		{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway", "oci://ghcr.io/agentgateway/charts/agentgateway", "--version", "1.8.1", "-n", "agentgateway", "--wait", "--timeout", "5m"},
		{"kubectl", "--context", ctx, "create", "namespace", "assayd-gateway"},
		{"kubectl", "--context", ctx, "label", "namespace", "assayd-gateway", "pod-security.kubernetes.io/enforce=baseline", "pod-security.kubernetes.io/enforce-version=latest"},
		{"kubectl", "--context", ctx, "apply", "-f", "-"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=condition=Programmed", "gateway/assayd", "--timeout=180s"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=create", "deploy/assayd", "--timeout=120s"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "rollout", "status", "deploy/assayd", "--timeout=300s"},
	} {
		steps = append(steps, map[string]any{"argv": argv})
	}
	steps[5]["stdin"] = "gateway_manifest"
	return steps
}

func writeFloorFile(t *testing.T, file string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(file, data, mode); err != nil {
		t.Fatal(err)
	}
}

func floorInstallHandoff(t *testing.T, fixture, scenario string, mutate func(map[string]any)) (string, string) {
	t.Helper()
	dir, archive := floorHandoff(t, fixture, scenario)
	file := filepath.Join(dir, "consumer.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var handoff map[string]any
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatal(err)
	}
	handoff["image_linux_amd64_digest"] = "sha256:" + strings.Repeat("b", 64)
	handoff["path_a"] = map[string]any{
		"context_slot": "CONTEXT", "release_namespace": "default", "setup": floorSetup(), "gateway_manifest": floorGateway,
		"gateway_values": map[string]any{"enabled": true, "managed": false, "name": "assayd", "namespace": "assayd-gateway",
			"servingUrl": "http://assayd.assayd-gateway.svc.cluster.local:8080", "url": "http://assayd.assayd-gateway.svc.cluster.local:8081"},
		"operator_ready": map[string]any{"namespace": "assayd-system", "selector": "app.kubernetes.io/component=agent-operator", "condition": "Ready", "timeout_seconds": 300, "poll_seconds": 2},
	}
	if mutate != nil {
		mutate(handoff)
	}
	data, err = json.Marshal(handoff)
	if err != nil {
		t.Fatal(err)
	}
	writeFloorFile(t, file, data, 0o600)
	return dir, archive
}

func floorPathA(m map[string]any) map[string]any { return m["path_a"].(map[string]any) }

func TestPublishedFloorInstallRejectsInvalidHandoff(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	for _, tc := range []struct {
		name, diagnostic string
		mutate           func(map[string]any)
	}{
		{"missing path_a", "Path A", func(m map[string]any) { delete(m, "path_a") }},
		{"context slot", "Path A", func(m map[string]any) { floorPathA(m)["context_slot"] = "OTHER" }},
		{"release namespace", "Path A", func(m map[string]any) { floorPathA(m)["release_namespace"] = "kube-system" }},
		{"setup order", "Path A setup", func(m map[string]any) { s := floorPathA(m)["setup"].([]map[string]any); s[6], s[7] = s[7], s[6] }},
		{"setup missing rollout", "Path A setup", func(m map[string]any) { p := floorPathA(m); p["setup"] = p["setup"].([]map[string]any)[:8] }},
		{"setup command", "Path A setup", func(m map[string]any) { floorPathA(m)["setup"].([]map[string]any)[1]["argv"].([]string)[0] = "bash" }},
		{"setup context", "Path A setup", func(m map[string]any) { floorPathA(m)["setup"].([]map[string]any)[0]["argv"].([]string)[2] = "ambient" }},
		{"setup stdin", "Path A setup", func(m map[string]any) { floorPathA(m)["setup"].([]map[string]any)[5]["stdin"] = "other_manifest" }},
		{"extra setup field", "Path A", func(m map[string]any) { floorPathA(m)["setup"].([]map[string]any)[0]["stdout"] = "{OUTPUT}" }},
		{"gateway yaml", "Path A Gateway fixture", func(m map[string]any) {
			floorPathA(m)["gateway_manifest"] = strings.Replace(floorGateway, "from: Same", "from: All", 1)
		}},
		{"gateway values", "Path A Gateway values", func(m map[string]any) { floorPathA(m)["gateway_values"].(map[string]any)["managed"] = true }},
		{"missing false", "Path A Gateway values", func(m map[string]any) { delete(floorPathA(m)["gateway_values"].(map[string]any), "managed") }},
		{"image override", "Path A", func(m map[string]any) { floorPathA(m)["gateway_values"].(map[string]any)["image"] = "unverified" }},
		{"operator deadline", "Path A operator readiness", func(m map[string]any) { floorPathA(m)["operator_ready"].(map[string]any)["timeout_seconds"] = 0 }},
		{"image record", "image descriptors", func(m map[string]any) { delete(m["record"].(map[string]any), "image_digest") }},
		{"image manifest", "image descriptors", func(m map[string]any) { delete(m, "image_linux_amd64_digest") }},
		{"archive-swap", "archive SHA-256 mismatch", nil},
		{"recipe-wrong-archive", "install recipe", nil},
		{"recipe-added-flag", "install recipe", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, tc.name, tc.mutate)
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "release-operator"} {
				writeFloorFile(t, filepath.Join(fixture, tool), []byte("#!/bin/bash\nprintf called >> \"${0%/*}/called\"\nexit 99\n"), 0o700)
			}
			cmd := exec.Command(filepath.Join(bin, "release-floor"), "floor-install", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+fixture)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.diagnostic) || strings.Contains(string(out), "PASS a3:") {
				t.Fatalf("expected %q without PASS: %v\n%s", tc.diagnostic, err, out)
			}
			if _, err := os.Stat(filepath.Join(fixture, "called")); !os.IsNotExist(err) {
				t.Fatalf("invalid handoff reached a tool: %v", err)
			}
		})
	}
}

// Reuse the below-floor fixture's ownership, isolation and cleanup responses.
// Only the subprocess boundary is stubbed: release-operator itself is real.
const floorInstallCases = `  'kubectl version --client -o json')
    if [[ $scenario == wrong-kubectl ]]; then printf '{"clientVersion":{"gitVersion":"v1.33.12"}}'; else printf '{"clientVersion":{"gitVersion":"v1.33.13"}}'; fi ;;
  'kind create cluster '*)
    case "$scenario" in
      create-residue) : > "$fixture/owned"; exit 2 ;;
      interrupt-create) kill -TERM "$PPID"; /bin/sleep 0.2 ;;
    esac
    ctx="kind-$cluster"
    current="$ctx" endpoint=127.0.0.1:12345 extra=''
    case "$scenario" in
      wrong-context) current=kind-other ;;
      wrong-endpoint) endpoint=127.0.0.1:54321 ;;
      exec-config) extra=$'\n    exec: {command: /bin/false}' ;;
    esac
    umask 077
    printf 'apiVersion: v1\nkind: Config\ncurrent-context: %s\nclusters:\n- name: %s\n  cluster: {server: "https://%s", certificate-authority-data: Y2E=}\ncontexts:\n- name: %s\n  context: {cluster: %s, user: %s}\nusers:\n- name: %s\n  user:\n    client-certificate-data: Y2VydA==\n    client-key-data: a2V5%s\n' "$current" "$ctx" "$endpoint" "$ctx" "$ctx" "$ctx" "$ctx" "$extra" > "$KUBECONFIG"
    : > "$fixture/owned"
    if [[ "$scenario" == create-success-mixed ]]; then : > "$fixture/foreign"; fi ;;
  'docker container port '*)
    [[ "$*" == "container port $owned_id 6443/tcp" ]] || exit 65
    printf '127.0.0.1:12345\n' ;;
  'kubectl '*'/version')
    if [[ "$scenario" == wrong-version ]]; then printf '{"gitVersion":"v1.32.11"}'; else printf '{"gitVersion":"v1.33.7"}'; fi ;;
  'kubectl '*' apply -f https:'*) [[ "$scenario" != gateway-api ]] ;;
  'helm '*' --install agentgateway-crds '*) [[ "$scenario" != gateway-crds ]] ;;
  'helm '*' --install agentgateway '*) [[ "$scenario" != gateway-controller ]] ;;
  'kubectl '*' create namespace '*) [[ "$scenario" != gateway-namespace ]] ;;
  'kubectl '*' label namespace '*) [[ "$scenario" != gateway-label ]] ;;
  'kubectl '*' apply -f -') /bin/cat > "$fixture/applied"; [[ "$scenario" != gateway-apply ]] ;;
  'kubectl '*' --for=condition=Programmed '*) [[ "$scenario" != not-programmed ]] ;;
  'kubectl '*' --for=create deploy/assayd '*) [[ "$scenario" != missing-deployment ]] ;;
  'kubectl '*' rollout status deploy/assayd '*)
    if [[ "$scenario" == archive-swap-after-setup ]]; then replace_archive; fi
    if [[ "$scenario" == interrupt-setup ]]; then
      (/bin/sleep 1; : > "$fixture/child-survived") &
      nested=$!
      kill -TERM "$PPID"
      wait "$nested"
    fi
    [[ "$scenario" != no-rollout ]] ;;
  'helm '*' install assayd '*)
    /bin/cp "$9" "$fixture/used-values"
    [[ "$scenario" != install-failed ]] ;;
  'helm '*' list '*)
    ns=default status=deployed version=0.11.0-rc.2 revision=1 app=0.11.0-rc.2
    case "$scenario" in
      no-release) printf '[]'; exit 0 ;;
      release-namespace) ns=other ;;
      release-chart) version=0.7.0 ;;
      release-app) app=0.7.0 ;;
      release-status) status=failed ;;
      release-revision) revision=2 ;;
    esac
    printf '[{"name":"assayd","namespace":"%s","chart":"assayd-%s","status":"%s","revision":"%s","app_version":"%s"}]' "$ns" "$version" "$status" "$revision" "$app" ;;
  'kubectl '*' get pods -l '*)
    [[ "$scenario" != operator-read-fail ]] || exit 2
    if [[ "$scenario" == operator-polls && ! -e "$fixture/polled" ]]; then
      : > "$fixture/polled"; printf '{"kind":"List","apiVersion":"v1","items":[]}'
    else /bin/cat "$fixture/pods.json"; fi ;;
`

const floorIdentityCases = `if [[ "$tool" == kubectl && "$1" == --kubeconfig=* ]]; then
  [[ ! ${KUBECONFIG+x} && "$2" == --context=kind-a3-floor-* && "$3" == --namespace=assayd-system && "$4" == --request-timeout=10s && "$5" == --cache-dir=* ]] || exit 66
  kube=${1#*=}; ctx=${2#*=}; cluster=${kube%/*}; cluster=${cluster##*/}; cluster=${cluster%.*}
  [[ "$ctx" == "kind-$cluster" && "$kube" == "$fixture/"*/kubeconfig && -f "$kube" && "$PATH" == "${kube%/*}/bin" ]] || exit 67
  [[ "$5" == "--cache-dir=$HOME/cache" ]] || exit 69
  shift 5
  case "$*" in
    'get -o json deployments.apps assayd-agent-operator')
      if [[ "$scenario" == interrupt-identity ]]; then
        /bin/mkdir -p "$HOME/cache"
        : > "$HOME/cache/discovery"
        printf '%s\n' "$HOME" > "$fixture/identity-home.tmp"
        /bin/mv "$fixture/identity-home.tmp" "$fixture/identity-home"
        exec /bin/sleep 5
      fi
      /bin/cat "$fixture/deployment.json" ;;
    'get -o json replicasets.apps') /bin/cat "$fixture/sets.json" ;;
    'get -o json pods') /bin/cat "$fixture/pods.json" ;;
    'get -o json serviceaccounts assayd-agent-operator') printf '{"metadata":{"name":"assayd-agent-operator","namespace":"assayd-system","uid":"sa-1"}}' ;;
    'get -o json nodes a3-node') printf '{"metadata":{"name":"a3-node","uid":"node-1"},"status":{"nodeInfo":{"operatingSystem":"linux","architecture":"amd64"}}}' ;;
    *) exit 68 ;;
  esac
  exit 0
fi
`

func floorInstallStubs(t *testing.T, fixture, scenario string) {
	t.Helper()
	stub := strings.Replace(floorToolStub, `fixture=${0%/*}`, `path=$0
if [[ -L "$path" ]]; then path=$(/usr/bin/readlink "$path"); fi
fixture=${path%/*}`, 1)
	stub = strings.Replace(stub, "# Bash 3.2", floorIdentityCases+"# Bash 3.2", 1)
	stub = strings.Replace(stub, `case "$tool $*" in`+"\n", `case "$tool $*" in`+"\n"+floorInstallCases, 1)
	stub = strings.Replace(stub, `if [[ "$tool" == kubectl ]]; then`, `if [[ "$tool" == kubectl && "$1" != version ]]; then`, 1)
	for _, name := range []string{"helm", "kind", "kubectl", "docker"} {
		writeFloorFile(t, filepath.Join(fixture, name), []byte(stub), 0o700)
	}
	writeFloorFile(t, filepath.Join(fixture, "scenario"), []byte(scenario), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "calls"), nil, 0o600)
	index := "ghcr.io/quinyte/assayd-operator@sha256:" + strings.Repeat("a", 64)
	runtime := "ghcr.io/quinyte/assayd-operator@sha256:" + strings.Repeat("b", 64)
	if scenario == "wrong-runtime" {
		runtime = "ghcr.io/quinyte/assayd-operator@sha256:" + strings.Repeat("c", 64)
	}
	const labels = `"app.kubernetes.io/component":"agent-operator"`
	const hash = `,"pod-template-hash":"current"`
	const ns = `"namespace":"assayd-system"`
	spec := `"serviceAccountName":"assayd-agent-operator","containers":[{"name":"operator","image":"` + index + `"}]`
	template := func(label string) string { return `{"metadata":{"labels":{` + label + `}},"spec":{` + spec + `}}` }
	owner := func(kind, name, uid string) string {
		return `"ownerReferences":[{"apiVersion":"apps/v1","controller":true,"kind":"` + kind + `","name":"` + name + `","uid":"` + uid + `"}]`
	}
	writeFloorFile(t, filepath.Join(fixture, "deployment.json"), []byte(`{"metadata":{"name":"assayd-agent-operator",`+ns+`,"uid":"dep-1","resourceVersion":"30","generation":1},"spec":{"selector":{"matchLabels":{`+labels+`}},"template":`+template(labels)+`},"status":{"observedGeneration":1}}`), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "sets.json"), []byte(`{"items":[{"metadata":{"name":"operator-current",`+ns+`,"uid":"rs-1",`+owner("Deployment", "assayd-agent-operator", "dep-1")+`},"spec":{"selector":{"matchLabels":{`+labels+hash+`}},"template":`+template(labels+hash)+`}}]}`), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "pods.json"), []byte(`{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"operator-ready",`+ns+`,"uid":"pod-1","labels":{`+labels+hash+`},`+owner("ReplicaSet", "operator-current", "rs-1")+`},"spec":{`+spec+`,"nodeName":"a3-node"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"operator","ready":true,"imageID":"`+runtime+`","state":{"running":{}}}]}}]}`), 0o600)
}

func TestPublishedFloorInstall(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-operator")
	buildFloorTool(t, bin, "release-pin")
	compiled := floorInstallRecipes(t, bin)

	for _, tc := range []struct {
		name, diagnostic, last string
		installed, removed     bool
	}{
		{"witness", "", "nodes\ta3-node", true, true},
		{"unwritable-stdout", "write evidence to stdout", "nodes\ta3-node", true, true},
		{"broken-stdout-pipe", "write evidence to stdout", "nodes\ta3-node", true, true},
		{"interrupt-identity", "verify running operator identity: context canceled", "get\t-o\tjson\tdeployments.apps\tassayd-agent-operator", true, true},
		{"operator-polls", "", "nodes\ta3-node", true, true},
		{"wrong-kubectl", "expected kubectl v1.33.13", "version\t--client", false, false},
		{"create-residue", "create kind cluster", "kind\tcreate", false, true},
		{"interrupt-create", "context canceled", "kind\tcreate", false, true},
		{"create-success-mixed", "unverified kind cluster ownership", "kind\tcreate", false, false},
		{"wrong-context", "kind kubeconfig", "container\tport", false, true},
		{"wrong-endpoint", "kind kubeconfig", "container\tport", false, true},
		{"exec-config", "kind kubeconfig", "container\tport", false, true},
		{"wrong-version", "expected Kubernetes v1.33.7", "get\t--raw\t/version", false, true},
		{"node-not-ready", "Ready node", "wait\t--for=condition=Ready", false, true},
		{"api-not-ready", "API readiness", "get\t--raw\t/readyz", false, true},
		{"gateway-api", "Gateway API", "apply\t-f\thttps:", false, true},
		{"gateway-crds", "agentgateway CRDs", "--install\tagentgateway-crds", false, true},
		{"gateway-controller", "agentgateway controller", "--install\tagentgateway\t", false, true},
		{"gateway-namespace", "Gateway namespace", "create\tnamespace", false, true},
		{"gateway-label", "label Gateway namespace", "label\tnamespace", false, true},
		{"gateway-apply", "apply Gateway", "apply\t-f\t-", false, true},
		{"not-programmed", "Gateway Programmed", "--for=condition=Programmed", false, true},
		{"missing-deployment", "Gateway Deployment creation", "--for=create\tdeploy/assayd", false, true},
		{"no-rollout", "Gateway Deployment rollout", "rollout\tstatus", false, true},
		{"interrupt-setup", "context canceled", "rollout\tstatus", false, true},
		{"archive-swap-after-setup", "archive SHA-256 mismatch", "rollout\tstatus", false, true},
		{"install-failed", "install verified chart", "install\tassayd", true, true},
		{"no-release", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"release-namespace", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"release-chart", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"release-app", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"release-status", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"release-revision", "expected one deployed assayd", "list\t--all-namespaces", true, true},
		{"operator-read-fail", "read operator readiness", "get\tpods\t-l", true, true},
		{"wrong-runtime", "verify running operator identity: operator-image-id: exit status 1", "nodes\ta3-node", true, true},
		{"delete-fail", "delete owned kind cluster", "nodes\ta3-node", true, true},
		{"delete-leftover", "owned kind cluster still exists", "nodes\ta3-node", true, true},
		{"delete-read-fail", "verify cleanup", "nodes\ta3-node", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var mutate func(map[string]any)
			if tc.name == "witness" {
				mutate = func(handoff map[string]any) {
					// Bind the install archive just as the trusted preflight worker does.
					var install map[string]any
					if err := json.Unmarshal(compiled.Recipes.Install, &install); err != nil {
						t.Fatal(err)
					}
					steps, ok := install["steps"].([]any)
					if !ok || len(steps) != 1 {
						t.Fatalf("expected exactly one compiled install step: %s", compiled.Recipes.Install)
					}
					argv := steps[0].(map[string]any)["argv"].([]any)
					for i, arg := range argv {
						if arg == "{ASSAYD_CHART_FILE}" {
							argv[i] = handoff["verified_chart"].(string)
						}
					}
					handoff["path_a"] = compiled.PathA
					handoff["recipes"].(map[string]any)["install"] = install
				}
			}
			dir, archive := floorInstallHandoff(t, fixture, tc.name, mutate)
			floorInstallStubs(t, fixture, tc.name)
			scratch := filepath.Join(fixture, "row-scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-floor"), "floor-install", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+scratch,
				"KUBECONFIG=/ambient-kubeconfig", "HOME=/ambient-home", "DOCKER_CONFIG=/ambient-docker", "HELM_REGISTRY_CONFIG=/ambient-registry",
				"DOCKER_HOST=unix:///fixture/docker.sock", "GH_TOKEN=secret", "DOCKER_AUTH_CONFIG=secret", "DOCKER_CONTEXT=ambient",
				"HELM_DRIVER=memory", "HELM_KUBEAPISERVER=https://ambient.invalid", "HTTPS_PROXY=https://ambient.invalid")
			var out []byte
			var identityHome string
			var before map[string]floorInput
			switch tc.name {
			case "unwritable-stdout":
				out, err = runFloorWithReadOnlyStdout(t, cmd)
			case "broken-stdout-pipe":
				read, write, pipeErr := os.Pipe()
				if pipeErr != nil {
					t.Fatal(pipeErr)
				}
				defer func() { _ = write.Close() }()
				if err := read.Close(); err != nil {
					t.Fatal(err)
				}
				var stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = write, &stderr
				err = cmd.Run()
				out = stderr.Bytes()
			case "interrupt-identity":
				before = floorInputTree(t, dir)
				out, identityHome, err = interruptFloorIdentity(t, ctx, cmd, fixture)
			default:
				out, err = cmd.CombinedOutput()
			}
			log, readErr := os.ReadFile(filepath.Join(fixture, "calls"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.diagnostic == "" {
				if err != nil || !strings.HasSuffix(string(out), "PASS a3:floor-install\n") || strings.Contains(string(out), "PASS a3:floor-smoke") {
					t.Fatalf("expected install slice witness: %v\n%s\n%s", err, out, log)
				}
			} else if err == nil || !strings.Contains(string(out), tc.diagnostic) || strings.Contains(string(out), "PASS a3:") {
				t.Fatalf("expected %q without PASS: %v\n%s\n%s", tc.diagnostic, err, out, log)
			}
			if tc.name == "interrupt-setup" {
				if _, err := os.Stat(filepath.Join(fixture, "child-survived")); !os.IsNotExist(err) {
					t.Fatalf("interrupted Gateway command left a child running: %v", err)
				}
			}
			checkFloorInstallCalls(t, fixture, archive, string(log), tc.last, tc.installed, tc.removed, tc.diagnostic == "")
			if tc.name == "interrupt-identity" {
				if after := floorInputTree(t, dir); !reflect.DeepEqual(after, before) {
					t.Fatalf("interrupted identity changed the verified inputs; checker home was %s", identityHome)
				}
				if want := scratch + string(os.PathSeparator); !strings.HasPrefix(identityHome, want) {
					t.Fatalf("identity home %s was not under owned row scratch %s", identityHome, scratch)
				}
				if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
					t.Fatalf("interrupted identity left row scratch residue: %v: %v", err, entries)
				}
				if _, err := os.Stat(filepath.Join(fixture, "owned")); !os.IsNotExist(err) {
					t.Fatalf("interrupted identity left the owned kind node: %v", err)
				}
				_, cleanup, _ := strings.Cut(string(log), "\ndocker\tcontainer\trm\t")
				if !strings.Contains(cleanup, "\ndocker\tcontainer\tls\t") {
					t.Fatalf("did not confirm absence after deleting the owned node:\n%s", log)
				}
			}
		})
	}
}

func TestPublishedFloorInstallSuppressesUnrecognizedIdentityStderr(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	for _, tc := range []struct {
		name, script, status string
	}{
		{"arbitrary category", `printf 'operator identity: private-fixture-value\n' >&2; exit 1`, "1"},
		{"multiline stderr", `printf 'operator identity: operator-image-id\nprivate fixture value\n' >&2; exit 1`, "1"},
		{"unprefixed category", `printf 'operator-image-id\n' >&2; exit 1`, "1"},
		{"unterminated category", `printf 'operator identity: operator-image-id' >&2; exit 1`, "1"},
		{"different exit status", `printf 'operator identity: operator-image-id\n' >&2; exit 2`, "2"},
		{"stdout on failure", `printf 'private fixture evidence'; printf 'operator identity: operator-image-id\n' >&2; exit 1`, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, tc.name, nil)
			floorInstallStubs(t, fixture, tc.name)
			writeFloorFile(t, filepath.Join(fixture, "release-operator"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-floor"), "floor-install", dir)
			cmd.Env = []string{"PATH=" + fixture, "TMPDIR=" + fixture, "DOCKER_HOST=unix:///fixture/docker.sock"}
			out, err := cmd.Output()
			want := "release floor: verify running operator identity: exit status " + tc.status + "\n"
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(out) != 0 || string(exit.Stderr) != want {
				t.Fatalf("expected only generic identity failure %q, stdout length %d, error %v", want, len(out), err)
			}
		})
	}
}

func interruptFloorIdentity(t *testing.T, ctx context.Context, cmd *exec.Cmd, fixture string) ([]byte, string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			data, err := os.ReadFile(filepath.Join(fixture, "identity-home"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			home := strings.TrimSpace(string(data))
			if _, err := os.Stat(filepath.Join(home, "cache", "discovery")); err != nil {
				t.Fatalf("identity did not write its private cache before cancellation: %v", err)
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("interrupt release-floor during first identity read: %v", err)
			}
			err = <-done
			return out.Bytes(), home, err
		case err := <-done:
			t.Fatalf("release-floor exited before the first identity read: %v\n%s", err, &out)
		case <-ctx.Done():
			err := <-done
			t.Fatalf("waiting for the first identity read: %v\n%s", err, &out)
		}
	}
}

type floorInput struct {
	mode fs.FileMode
	data string
}

func floorInputTree(t *testing.T, dir string) map[string]floorInput {
	t.Helper()
	tree := os.DirFS(dir)
	entries := make(map[string]floorInput)
	if err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var data []byte
		if !entry.IsDir() {
			data, err = fs.ReadFile(tree, path)
		}
		entries[path] = floorInput{mode: info.Mode(), data: string(data)}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return entries
}

type compiledFloorRecipes struct {
	PathA        json.RawMessage `json:"path_a"`
	SmokeAuth    json.RawMessage `json:"smoke_auth"`
	EvalHold     json.RawMessage `json:"eval_hold"`
	BackendSetup json.RawMessage `json:"backend_setup"`
	Recipes      struct {
		Install json.RawMessage `json:"install"`
		Render  json.RawMessage `json:"upgrade-render"`
		Upgrade json.RawMessage `json:"upgrade"`
	} `json:"recipes"`
}

func floorInstallRecipes(t *testing.T, bin string) compiledFloorRecipes {
	t.Helper()
	dir := t.TempDir()
	root := repoRoot(t)
	install, err := os.ReadFile(filepath.Join(root, "docs", "install.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, heading, found := strings.Cut(string(install), "### Path A: Published chart ")
	version, _, _ := strings.Cut(heading, " ")
	if !found || version == "" {
		t.Fatal("expected published Path A chart version")
	}
	supply, err := os.ReadFile(filepath.Join(root, "docs", "supply-chain.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, subdir := range []string{"docs", "examples"} {
		if err := os.Mkdir(filepath.Join(dir, subdir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for doc, data := range map[string][]byte{"install.md": install, "supply-chain.md": supply} {
		writeFloorFile(t, filepath.Join(dir, "docs", doc), []byte(strings.ReplaceAll(string(data), version, "0.11.0-rc.2")), 0o600)
	}
	for _, fixture := range []string{"examples/echo-suite.yaml", "examples/echo-agent.yaml", "examples/bad-revision.yaml"} {
		data, err := os.ReadFile(filepath.Join(root, fixture))
		if err != nil {
			t.Fatal(err)
		}
		writeFloorFile(t, filepath.Join(dir, fixture), data, 0o600)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	cmd := exec.Command(filepath.Join(bin, "release-pin"), "recipes", dir, "v0.11.0-rc.2", strings.Repeat("b", 40), digest, digest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("compile typed Path A fixture: %v\n%s", err, out)
	}
	var data compiledFloorRecipes
	if err := json.Unmarshal(out, &data); err != nil {
		t.Fatalf("expected compiled install recipe: %v\n%s", err, out)
	}
	return data
}

func checkFloorInstallCalls(t *testing.T, fixture, archive, log, last string, installed, removed, witness bool) {
	t.Helper()
	var ctx, kube string
	var stages []string
	var installs, removes, polls int
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		args := strings.Split(strings.TrimSuffix(line, "\t"), "\t")
		switch {
		case strings.HasPrefix(line, "kind\tcreate\tcluster\t"):
			const pin = "kindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040"
			if len(args) != 14 || ctx != "" || args[3] != "--name" || !strings.HasPrefix(args[4], "a3-floor-") || args[5] != "--kubeconfig" || !strings.HasPrefix(args[6], fixture+"/") ||
				strings.Join(args[7:], "\t") != strings.Join([]string{"--image", pin, "--wait", "5m", "--config", filepath.Join(filepath.Dir(args[6]), "kind.yaml"), "--retain"}, "\t") {
				t.Fatalf("wrong kind create: %s", line)
			}
			ctx, kube = "kind-"+args[4], args[6]
			stages = append(stages, line)
		case strings.HasPrefix(line, "docker\tcontainer\trm\t"):
			removes++
			if strings.Join(args, "\t") != "docker\tcontainer\trm\t--force\t--volumes\t"+strings.Repeat("a", 64) {
				t.Fatalf("unowned cleanup: %s", line)
			}
		case strings.HasPrefix(line, "kind\tdelete\t"):
			t.Fatalf("by-name cleanup: %s", line)
		case strings.HasPrefix(line, "docker\tcontainer\tport\t"):
			stages = append(stages, line)
		case strings.Contains(line, "\tinstall\tassayd\t"):
			installs++
			want := []string{"helm", "--kube-context", ctx, "install", "assayd", archive, "-n", "default", "-f", filepath.Join(filepath.Dir(kube), "values.yaml"), "--timeout", "5m"}
			if strings.Join(args, "\t") != strings.Join(want, "\t") {
				t.Fatalf("not the exact normal install: %s", line)
			}
			stages = append(stages, line)
		case strings.HasPrefix(line, "kubectl\t"), strings.HasPrefix(line, "helm\t--kube-context\t"):
			stages = append(stages, line)
			if strings.Contains(line, "\tget\tpods\t-l\t") {
				polls++
			}
		}
	}
	// The identity checker rereads the Deployment after checking the node.
	if strings.Contains(last, "nodes") && witness {
		last = "deployments.apps\tassayd-agent-operator"
	}
	if !witness && strings.Contains(last, "nodes") && !strings.Contains(log, "nodes\ta3-node") {
		t.Fatalf("identity checker did not reach node and runtime reads:\n%s", log)
	}
	if installs != boolCount(installed) || removes != boolCount(removed) || len(stages) == 0 || (!strings.Contains(last, "nodes") && !strings.Contains(stages[len(stages)-1], last)) {
		t.Fatalf("wrong transition (last=%s, installs=%d removes=%d):\n%s", last, installs, removes, log)
	}
	if !witness {
		return
	}
	if strings.Count(log, "docker\tcontainer\tls\t") != 3 || !strings.Contains(log[strings.LastIndex(log, "docker\tcontainer\trm\t"):], "\ndocker\tcontainer\tls\t") {
		t.Fatalf("did not verify absence after removing owned node:\n%s", log)
	}
	if _, err := os.Stat(filepath.Dir(kube)); !os.IsNotExist(err) {
		t.Fatalf("private runner state not removed: %v", err)
	}
	for _, step := range floorSetup() {
		argv := step["argv"].([]string)
		var calls int
		for _, line := range stages {
			args := strings.Split(strings.TrimSuffix(line, "\t"), "\t")
			if argv[0] == "kubectl" && len(args) >= 6 && args[0] == "kubectl" && args[1] == "--kubeconfig" && args[2] == kube && args[3] == "--context" && args[4] == ctx &&
				strings.HasPrefix(args[5], "--request-timeout=") && reflect.DeepEqual(args[6:], argv[3:]) {
				calls++
			}
			if argv[0] == "helm" && len(args) >= 3 && args[0] == "helm" && args[1] == "--kube-context" && args[2] == ctx && reflect.DeepEqual(args[3:], argv[3:]) {
				calls++
			}
		}
		if calls != 1 {
			t.Fatalf("expected exactly one bound setup step %v, got %d:\n%s", argv, calls, log)
		}
	}

	prev := -1
	for _, needle := range []string{"get\t--raw\t/version", "wait\t--for=condition=Ready", "get\t--raw\t/readyz", "apply\t-f\thttps:", "--install\tagentgateway-crds\t", "--install\tagentgateway\t", "create\tnamespace\tassayd-gateway", "label\tnamespace\tassayd-gateway", "apply\t-f\t-\t", "--for=condition=Programmed", "--for=create\tdeploy/assayd", "rollout\tstatus\tdeploy/assayd", "install\tassayd\t", "list\t--all-namespaces", "get\tpods\t-l\t", "get\t-o\tjson\tdeployments.apps", "nodes\ta3-node", "docker\tcontainer\trm\t"} {
		at := strings.Index(log, needle)
		if at <= prev {
			t.Fatalf("missing or misordered %q:\n%s", needle, log)
		}
		prev = at
	}
	if _, err := os.Stat(filepath.Join(fixture, "polled")); err == nil && polls != 2 {
		t.Fatalf("empty readiness list was not polled again: %d", polls)
	}
	applied, err := os.ReadFile(filepath.Join(fixture, "applied"))
	if err != nil || string(applied) != floorGateway {
		t.Fatalf("wrong Gateway stdin: %v\n%s", err, applied)
	}
	values, err := os.ReadFile(filepath.Join(fixture, "used-values"))
	if err != nil {
		t.Fatal(err)
	}
	var overrides map[string]any
	if err := json.Unmarshal(values, &overrides); err != nil {
		t.Fatalf("invalid values: %v\n%s", err, values)
	}
	wantValues := `{"gateway":{"enabled":true,"managed":false,"namespace":"assayd-gateway","name":"assayd","servingUrl":"http://assayd.assayd-gateway.svc.cluster.local:8080","url":"http://assayd.assayd-gateway.svc.cluster.local:8081"},"admission":{"apiKeyWriters":{"groups":["system:masters","kubeadm:cluster-admins"]}}}`
	var want map[string]any
	if err := json.Unmarshal([]byte(wantValues), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(overrides, want) {
		t.Fatalf("wrong reviewed values: %s", values)
	}
}
