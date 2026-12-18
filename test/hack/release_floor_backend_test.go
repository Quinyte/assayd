// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPublishedFloorBackendRejectsInvalidHandoff(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-pin")
	compiled := floorInstallRecipes(t, bin)
	for _, tc := range []struct {
		name, path string
		value      any
	}{
		{name: "missing"},
		{"null", "", json.RawMessage(`null`)},
		{"context", "context_slot", "OTHER"},
		{"executable", "argv", []string{"bash"}},
		{"version", "writer.api_version", "authentication.k8s.io/v1beta1"},
		{"review kind", "writer.kind", "SubjectAccessReview"},
		{"username slot", "writer.username_path", []string{"status", "userInfo", "groups"}},
		{"values slot", "writer.values_path", []string{"admission", "toolRouteWriters", "users"}},
		{"runtime username", "writer.username", "fixed-admin"},
		{"pattern", "writer.username_pattern", ".*"},
		{"reserved", "writer.reserved_prefixes", []string{"system:", "other:"}},
		{"broad groups", "writer.groups", []string{"system:masters"}},
		{"missing groups", "writer.groups", nil},
		{"null groups", "writer.groups", json.RawMessage(`null`)},
		{"attestation version", "attestation.api_version", "v2"},
		{"attestation kind", "attestation.kind", "Secret"},
		{"attestation slot", "attestation.namespace_slot", "RELEASE_NS"},
		{"attestation name", "attestation.name", "different-configmap"},
		{"token key", "attestation.token_key", "other"},
		{"pending key", "attestation.loss_pending_key", "other"},
		{"token pattern", "attestation.token_pattern", ".*"},
		{"object version", "backend.api_version", "agentgateway.dev/v1"},
		{"object kind", "backend.kind", "Secret"},
		{"object namespace", "backend.namespace", "kube-system"},
		{"object name", "backend.name", "other"},
		{"object label", "backend.attestation_label", "other"},
		{"stateful", "backend.session_routing", "Stateful"},
		{"target name", "backend.static_target.name", "other"},
		{"target host", "backend.static_target.host", "external.example"},
		{"target port", "backend.static_target.port", "8080"},
		{"port drift", "backend.static_target.port", 80},
		{"extra target field", "backend.static_target.backendRef", map[string]any{"name": "other"}},
		{"create first", "create_order", []string{"create", "server-dry-run"}},
		{"extra create", "create_order", []string{"server-dry-run", "create", "create"}},
		{"duplicate member", "", json.RawMessage(strings.Replace(string(compiled.BackendSetup), `"context_slot":"CONTEXT"`, `"context_slot":"OTHER","context_slot":"CONTEXT"`, 1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, "valid-install", func(m map[string]any) {
				if tc.path == "" {
					if tc.value != nil {
						m["backend_setup"] = tc.value
					}
					return
				}
				var backend map[string]any
				if err := json.Unmarshal(compiled.BackendSetup, &backend); err != nil {
					t.Fatal(err)
				}
				m["backend_setup"] = backend
				dst := backend
				path := strings.Split(tc.path, ".")
				for _, part := range path[:len(path)-1] {
					dst = dst[part].(map[string]any)
				}
				key := path[len(path)-1]
				if tc.value == nil {
					delete(dst, key)
				} else {
					dst[key] = tc.value
				}
			})
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "release-operator"} {
				writeFloorFile(t, filepath.Join(fixture, tool), []byte("#!/bin/bash\n: > \"${0%/*}/called\"\nexit 99\n"), 0o700)
			}
			cmd := exec.Command(filepath.Join(bin, "release-floor"), "floor-backend", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+fixture)
			out, err := cmd.CombinedOutput()
			diagnostic := "invalid backend_setup"
			if tc.name == "duplicate member" {
				diagnostic = `duplicate object member name "context_slot" within "/backend_setup"`
			}
			if err == nil || !strings.Contains(string(out), diagnostic) || strings.Contains(string(out), "PASS a3:") {
				t.Fatalf("expected backend_setup rejection before provisioning: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(fixture, "called")); !os.IsNotExist(err) {
				t.Fatalf("invalid backend_setup reached a subprocess: %v", err)
			}
		})
	}
}

const (
	floorBackendToken = "935d03f1-37d9-47e3-abe0-4d965bb709c0-bcdefghijklmnopqrstuvwxyza"
	floorBackendUser  = "floor-admin@example.org"
	floorBackendCM    = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"assayd-system","name":"assayd-tool-attestation","resourceVersion":"71"},"data":{"token":"` + floorBackendToken + `"}}`
	floorBackendSSR   = `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","metadata":{"creationTimestamp":null},"status":{"userInfo":{"username":"` + floorBackendUser + `","groups":["kubeadm:cluster-admins","system:masters","system:authenticated","fixture-not-a-writer"]}}}`
)

const floorBackendCases = `  'kubectl '*' auth whoami -o json')
    /bin/cat "$fixture/whoami.json"
    if [[ "$scenario" == writer-refused ]]; then /bin/cat "$fixture/private-marker" >&2; exit 7; fi ;;
  'kubectl '*' -n assayd-system get configmap assayd-tool-attestation -o json')
    if [[ "$scenario" == cancel-token-read ]]; then kill -TERM "$PPID"; exec /bin/sleep 30; fi
    /bin/cat "$fixture/attestation.json"
    /bin/cat "$fixture/private-marker" >&2
    [[ "$scenario" != token-read-refused ]] || exit 8 ;;
  'kubectl '*' create --dry-run=server -f -')
    /bin/cat > "$fixture/dry-stdin"
    /bin/cat "$fixture/private-marker" >&2
    /bin/cat "$fixture/private-marker"
    [[ "$scenario" != dry-refused ]] || exit 9 ;;
  'kubectl '*' create -f -')
    /bin/cat > "$fixture/create-stdin"
    /bin/cat "$fixture/private-marker" >&2
    /bin/cat "$fixture/private-marker"
    if [[ "$scenario" == cleanup-mixed ]]; then : > "$fixture/foreign"; fi
    [[ "$scenario" != create-refused ]] || exit 10 ;;
`

func TestPublishedFloorBackendExercisesOwnedInstall(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, bin, name)
	}
	compiled := floorInstallRecipes(t, bin)
	for _, tc := range []struct {
		name, diagnostic string
		writer, cm       string
		want             string // attempted Backend stages: W = whoami, T = token, D = dry run, C = create
		retain           bool
	}{
		{name: "witness", want: "WTDC"},
		{name: "wrong-context", diagnostic: "kind kubeconfig"},
		{name: "wrong-version", diagnostic: "expected Kubernetes v1.33.7"},
		{name: "writer-refused", diagnostic: "check Backend writer: exit 7", want: "W"},
		{name: "writer-version", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, "/v1", "/v1beta1", 1), want: "W"},
		{name: "writer-kind", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, "SelfSubjectReview", "SubjectAccessReview", 1), want: "W"},
		{name: "writer-two-objects", diagnostic: "invalid SelfSubjectReview", writer: floorBackendSSR + floorBackendSSR, want: "W"},
		{name: "writer-empty", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, floorBackendUser, "", 1), want: "W"},
		{name: "writer-malformed", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, floorBackendUser, "bad user", 1), want: "W"},
		{name: "writer-system", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, floorBackendUser, "system:admin", 1), want: "W"},
		{name: "writer-kubeadm", diagnostic: "invalid SelfSubjectReview", writer: strings.Replace(floorBackendSSR, floorBackendUser, "kubeadm:admin", 1), want: "W"},
		{name: "wrong-runtime", diagnostic: "verify running operator identity", want: "W"},
		{name: "archive-swap-after-setup", diagnostic: "archive SHA-256 mismatch", want: "W"},
		{name: "token-read-refused", diagnostic: "read Backend attestation: exit 8", want: "WT"},
		{name: "token-version", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, `"v1"`, `"v2"`, 1), want: "WT"},
		{name: "token-kind", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, "ConfigMap", "Secret", 1), want: "WT"},
		{name: "token-namespace", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, "assayd-system", "kube-system", 1), want: "WT"},
		{name: "token-name", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, "assayd-tool-attestation", "other", 1), want: "WT"},
		{name: "token-pending-false", diagnostic: "lossPending is present", cm: strings.Replace(floorBackendCM, `"token":`, `"lossPending":"false","token":`, 1), want: "WT"},
		{name: "token-pending-empty", diagnostic: "lossPending is present", cm: strings.Replace(floorBackendCM, `"token":`, `"lossPending":"","token":`, 1), want: "WT"},
		{name: "token-missing", diagnostic: "missing or malformed token", cm: strings.Replace(floorBackendCM, `"token"`, `"other"`, 1), want: "WT"},
		{name: "token-wrong-type", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, `"`+floorBackendToken+`"`, `42`, 1), want: "WT"},
		{name: "token-bad-tail", diagnostic: "missing or malformed token", cm: strings.Replace(floorBackendCM, floorBackendToken, floorBackendToken[:62]+"b", 1), want: "WT"},
		{name: "token-bad-uuid", diagnostic: "missing or malformed token", cm: strings.Replace(floorBackendCM, floorBackendToken, "G"+floorBackendToken[1:], 1), want: "WT"},
		{name: "token-duplicate", diagnostic: "invalid attestation ConfigMap", cm: strings.Replace(floorBackendCM, `"token":`, `"token":"other","token":`, 1), want: "WT"},
		{name: "token-trailing-object", diagnostic: "invalid attestation ConfigMap", cm: floorBackendCM + `{}`, want: "WT"},
		{name: "cancel-token-read", diagnostic: "read Backend attestation: context canceled", want: "WT"},
		{name: "dry-refused", diagnostic: "Backend server dry run: exit 9", want: "WTD"},
		{name: "create-refused", diagnostic: "create Backend: exit 10", want: "WTDC"},
		{name: "cleanup-mixed", diagnostic: "unverified kind cluster ownership", want: "WTDC", retain: true},
		{name: "delete-leftover", diagnostic: "owned kind cluster still exists", want: "WTDC", retain: true},
		{name: "delete-read-fail", diagnostic: "verify cleanup", want: "WTDC", retain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, archive := floorInstallHandoff(t, fixture, tc.name, func(m map[string]any) {
				m["path_a"], m["backend_setup"] = compiled.PathA, compiled.BackendSetup
			})
			floorInstallStubs(t, fixture, tc.name)
			backendFloorStubs(t, fixture, tc.writer, tc.cm)
			before := floorInputTree(t, dir)
			scratch := filepath.Join(fixture, "row-scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-floor"), "floor-backend", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+scratch,
				"KUBECONFIG=/ambient-kubeconfig", "DOCKER_HOST=unix:///fixture/docker.sock", "GH_TOKEN="+floorBackendToken)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			log, readErr := os.ReadFile(filepath.Join(fixture, "calls"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(stdout.String()+stderr.String()+string(log), floorBackendToken) {
				t.Fatal("attestation value escaped stdin and in-memory kubectl output")
			}
			if _, err := os.Stat(filepath.Join(fixture, "leaked")); !os.IsNotExist(err) {
				t.Fatalf("attestation value was passed to a subprocess in its argv or environment: %v", err)
			}
			if tc.diagnostic == "" {
				if err != nil || stderr.Len() != 0 || strings.Count(stdout.String(), "PASS ") != 1 ||
					!strings.HasSuffix(stdout.String(), "PASS a3:floor-backend\n") || !strings.Contains(stdout.String(), "readiness and MCP traffic not checked") {
					t.Fatalf("expected only the Backend slice verdict: %v\nstdout: %s\nstderr: %s\n%s", err, &stdout, &stderr, log)
				}
			} else if err == nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.diagnostic) || strings.Contains(stderr.String(), "PASS ") {
				t.Fatalf("expected %q without evidence or PASS: %v\nstdout: %s\nstderr: %s\n%s", tc.diagnostic, err, &stdout, &stderr, log)
			}
			if !reflect.DeepEqual(floorInputTree(t, dir), before) && tc.name != "archive-swap-after-setup" {
				t.Fatal("Backend slice changed the private verified inputs")
			}
			checkFloorBackendCalls(t, fixture, archive, string(log), tc.want, tc.name, tc.retain)
			checkFloorBackendScratch(t, scratch, tc.retain)
		})
	}
}

func backendFloorStubs(t *testing.T, fixture, writer, cm string) {
	t.Helper()
	if writer == "" {
		writer = floorBackendSSR
	}
	if cm == "" {
		cm = floorBackendCM
	}
	writeFloorFile(t, filepath.Join(fixture, "whoami.json"), []byte(writer), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "attestation.json"), []byte(cm), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "private-marker"), []byte(floorBackendToken), 0o600)
	for _, tool := range []string{"helm", "kind", "docker", "kubectl"} {
		file := filepath.Join(fixture, tool)
		stub, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		s := strings.Replace(string(stub), `printf '%s\t'`, `marker=$(<"$fixture/private-marker")
if [[ "$*" == *"$marker"* || $(/usr/bin/env) == *"$marker"* ]]; then : > "$fixture/leaked"; exit 63; fi
printf '%s\t'`, 1)
		if tool == "kubectl" {
			s = strings.Replace(s, `case "$tool $*" in`+"\n", `case "$tool $*" in`+"\n"+floorBackendCases, 1)
		}
		writeFloorFile(t, file, []byte(s), 0o700)
	}
}

func checkFloorBackendCalls(t *testing.T, fixture, archive, log, want, scenario string, retain bool) {
	t.Helper()
	var kube, context, stages string
	var whoamiAt, helmAt, identityAt, tokenAt, createAt, removeAt, absenceAt int
	for i, line := range strings.Split(log, "\n") {
		args := strings.Split(strings.TrimSuffix(line, "\t"), "\t")
		const pin = "kindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040"
		switch {
		case strings.HasPrefix(line, "kind\tcreate\tcluster\t"):
			if kube != "" || len(args) != 14 || args[7] != "--image" || args[8] != pin {
				t.Fatalf("unexpected floor node provisioning: %s", line)
			}
			kube, context = args[6], "kind-"+args[4]
		case strings.Contains(line, "\tapply\t-f\thttps:") || strings.Contains(line, "\t--install\tagentgateway"):
			if whoamiAt == 0 || (want == "W" && scenario != "wrong-runtime" && scenario != "archive-swap-after-setup") {
				t.Fatalf("Path A wrote without a checked Backend writer: %s", line)
			}
		case strings.Contains(line, "\tinstall\tassayd\t"):
			if helmAt != 0 {
				t.Fatalf("duplicate Helm install: %s", line)
			}
			helmAt = i
			expected := []string{"helm", "--kube-context", context, "install", "assayd", archive, "-n", "default", "-f", filepath.Join(filepath.Dir(kube), "values.yaml"), "--timeout", "5m"}
			if !reflect.DeepEqual(args, expected) {
				t.Fatalf("unexpected normal Helm install: %s", line)
			}
		case strings.Contains(line, "\tget\t-o\tjson\tdeployments.apps\tassayd-agent-operator\t"):
			identityAt = i // the last read brackets the real identity checker
		case strings.HasPrefix(line, "docker\tcontainer\trm\t"):
			if removeAt != 0 || line != "docker\tcontainer\trm\t--force\t--volumes\t"+strings.Repeat("a", 64)+"\t" {
				t.Fatalf("unexpected Docker removal: %s", line)
			}
			removeAt = i
		case strings.HasPrefix(line, "docker\tcontainer\tls\t"):
			absenceAt = i
		case strings.HasPrefix(line, "kind\tdelete\t"), strings.Contains(line, "\tdelete\t"), strings.Contains(line, "\tService\t"), strings.Contains(line, "\texec\t"):
			t.Fatalf("unexpected cleanup, fixture or traffic command: %s", line)
		case strings.Contains(line, "\tauth\twhoami\t"):
			whoamiAt = i
			stages += "W"
			checkFloorBackendKubeArgs(t, args, kube, context, "auth", "whoami", "-o", "json")
		case strings.Contains(line, "\tget\tconfigmap\tassayd-tool-attestation\t"):
			tokenAt = i
			stages += "T"
			checkFloorBackendKubeArgs(t, args, kube, context, "-n", "assayd-system", "get", "configmap", "assayd-tool-attestation", "-o", "json")
		case strings.Contains(line, "\tcreate\t--dry-run=server\t"):
			stages += "D"
			checkFloorBackendKubeArgs(t, args, kube, context, "create", "--dry-run=server", "-f", "-")
		case strings.Contains(line, "\tcreate\t-f\t-\t"):
			createAt = i
			stages += "C"
			checkFloorBackendKubeArgs(t, args, kube, context, "create", "-f", "-")
		}
	}
	if stages != want || (helmAt > 0 && (whoamiAt == 0 || whoamiAt >= helmAt)) ||
		(tokenAt > 0 && (helmAt == 0 || identityAt <= helmAt || identityAt >= tokenAt)) {
		t.Fatalf("wrong Backend/install transition: got %q, want %q:\n%s", stages, want, log)
	}
	if (scenario == "cleanup-mixed" && removeAt != 0) || (scenario != "cleanup-mixed" && (removeAt == 0 || removeAt <= createAt || absenceAt <= removeAt)) {
		t.Fatalf("expected owned-only cleanup and subsequent absence check:\n%s", log)
	}
	if scenario == "witness" || strings.HasPrefix(want, "WT") {
		checkFloorBackendValues(t, fixture)
	}
	if scenario == "witness" {
		checkFloorBackendManifest(t, fixture)
	}
	if !strings.Contains(want, "C") {
		if _, err := os.Stat(filepath.Join(fixture, "create-stdin")); !os.IsNotExist(err) {
			t.Fatalf("Backend create got input after a failed prerequisite: %v", err)
		}
	}
}

func checkFloorBackendKubeArgs(t *testing.T, args []string, kube, context string, command ...string) {
	t.Helper()
	if kube == "" || len(args) < 6 || !reflect.DeepEqual(args[:6], []string{"kubectl", "--kubeconfig", kube, "--context", context, "--request-timeout=30s"}) ||
		!reflect.DeepEqual(args[6:], command) {
		t.Fatalf("Backend command did not use the owned kubeconfig, context and bounded arguments: %q", args)
	}
}

func checkFloorBackendValues(t *testing.T, fixture string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture, "used-values"))
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"gateway":{"enabled":true,"managed":false,"namespace":"assayd-gateway","name":"assayd","servingUrl":"http://assayd.assayd-gateway.svc.cluster.local:8080","url":"http://assayd.assayd-gateway.svc.cluster.local:8081"},"admission":{"apiKeyWriters":{"groups":["system:masters","kubeadm:cluster-admins"]},"backendWriters":{"users":["floor-admin@example.org"],"groups":[]}}}`
	var actual, want map[string]any
	if json.Unmarshal(data, &actual) != nil || json.Unmarshal([]byte(wantJSON), &want) != nil || !reflect.DeepEqual(actual, want) {
		t.Fatal("Helm values did not preserve exactly the reviewed overrides plus the observed Backend user and empty groups")
	}
}

func checkFloorBackendManifest(t *testing.T, fixture string) {
	t.Helper()
	dry, err := os.ReadFile(filepath.Join(fixture, "dry-stdin"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := os.ReadFile(filepath.Join(fixture, "create-stdin"))
	if err != nil {
		t.Fatal(err)
	}
	const manifest = `apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: mcp-tools
  namespace: assayd-gateway
  labels:
    assayd.dev/tool-backend: "` + floorBackendToken + `"
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: mcpserver.assayd-gateway.svc.cluster.local
        port: 8080
`
	if !bytes.Equal(dry, created) || string(dry) != manifest {
		t.Fatal("dry run and create did not receive identical reviewed attested Backend manifests")
	}
}

func checkFloorBackendScratch(t *testing.T, scratch string, retain bool) {
	t.Helper()
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != boolCount(retain) {
		t.Fatalf("wrong row scratch custody (retain=%v): %v: %v", retain, entries, err)
	}
	if retain {
		row := filepath.Join(scratch, entries[0].Name())
		data, err := os.ReadFile(filepath.Join(row, "owner-token"))
		name, _, _ := strings.Cut(entries[0].Name(), ".")
		if err != nil || string(data) != name+"\n" {
			t.Fatalf("lost the owned marker on unproven cleanup: %v", err)
		}
		for path, entry := range floorInputTree(t, row) {
			if strings.Contains(entry.data, floorBackendToken) {
				t.Fatalf("attestation persisted in row scratch file %s", path)
			}
		}
	}
}
