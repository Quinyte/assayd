// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// examples/google-adk/tool-server.sh, with docker and kubectl replaced by stubs.
// hack/examples-test.sh runs it on a cluster, where it works; these rows are
// what it says when it cannot.

const toolServerStub = `#!/bin/bash
D="%s"
args=" $* "
show() { if [[ -f "$D/$1" ]]; then cat "$D/$1"; fi; }
echo "$(basename "$0") KUBECONFIG=${KUBECONFIG:-}$args" >> "$D/log"
if [[ "$args" == " build "* ]]; then echo "attestations off: ${BUILDX_NO_DEFAULT_ATTESTATIONS:-}, from $PWD" >> "$D/log"; fi
case "$(basename "$0")$args" in
  "docker build "*) show build-error >&2; [[ ! -f "$D/build-error" ]] ;;
  "docker push "*) show push-error >&2; [[ ! -f "$D/push-error" ]] ;;
  "docker image inspect "*) show digests ;;
  *" --raw /readyz "*) show cluster-down >&2; [[ ! -f "$D/cluster-down" ]] ;;
  *" -n assayd-system get configmap assayd-tool-attestation "*) show attestation.json ;;
  *" -n assayd-gateway rollout status deployment/mcpserver "*) show rollout-error >&2; [[ ! -f "$D/rollout-error" ]] ;;
  *" create --dry-run=client "*) show backend.json ;;
  *" apply -f - "*)
    n=$(($(cat "$D/applies" 2>/dev/null || echo 0) + 1)); echo "$n" > "$D/applies"
    cat > "$D/applied-$n"
    if [[ "$n" == 2 && -f "$D/apply-error" ]]; then cat "$D/apply-error" >&2; exit 1; fi ;;
  *) echo "the stub does not know: $args" >&2; exit 99 ;;
esac
`

func TestToolServerScript(t *testing.T) {
	const address, digest = "localhost:5007/assayd-mcpserver", "@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	backend, err := yaml.YAMLToJSON(readFile(t, "google-adk/tool-backend.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		files   map[string]string // what differs from a working cluster; "" removes the file
		without string            // a program that is not installed
		args    []string
		code    int
		want    string
		applies int // how many of the two files it applied
	}{
		"it works":               {want: "The tool server is running", applies: 2},
		"an argument":            {args: []string{"x"}, code: 2, want: "Usage: "},
		"no quickstart":          {files: map[string]string{"assayd-quickstart-stub/kubeconfig": ""}, code: 1, want: "Run it first: make quickstart"},
		"an older quickstart":    {files: map[string]string{"assayd-quickstart-stub/registry-address": ""}, code: 1, want: "Run it first: make quickstart"},
		"no jq":                  {without: "jq", code: 1, want: "error: jq is required but was not found."},
		"the cluster is down":    {files: map[string]string{"cluster-down": "refused\n"}, code: 1, want: "refused\nerror: the quickstart cluster does not answer."},
		"it does not start":      {files: map[string]string{"rollout-error": "timed out\n"}, code: 1, want: "timed out\n", applies: 1},
		"it does not build":      {files: map[string]string{"build-error": "no such file\n"}, code: 1, want: "no such file\nerror: the tool server's image did not build"},
		"it cannot be pushed":    {files: map[string]string{"push-error": "refused\n"}, code: 1, want: "refused\nerror: the tool server's image did not build, or did not reach"},
		"it has no digest":       {files: map[string]string{"digests": "ghcr.io/a/b@sha256:2\n"}, code: 1, want: "Docker gave no digest"},
		"the token is not valid": {files: map[string]string{"attestation.json": `{"data":{"token":"feed","lossPending":"x"}}`}, code: 1, want: "no approval token to give right now", applies: 1},
		"there is no token":      {files: map[string]string{"attestation.json": `{"data":{}}`}, code: 1, want: "no approval token to give right now", applies: 1},
		"not an administrator":   {files: map[string]string{"apply-error": "denied by policy\n"}, code: 1, want: "denied by policy\nerror: the cluster did not accept the approval.", applies: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			files := map[string]string{
				"assayd-quickstart-stub/kubeconfig":       "\n",
				"assayd-quickstart-stub/registry-address": "localhost:5007\n",
				"digests":          "ghcr.io/a/b@sha256:2\n" + address + digest + "\n",
				"attestation.json": `{"data":{"token":"feed"}}`,
				"backend.json":     string(backend),
				"bin/docker":       fmt.Sprintf(toolServerStub, dir),
				"bin/kubectl":      fmt.Sprintf(toolServerStub, dir),
			}
			for file, content := range tc.files {
				files[file] = content
			}
			for file, content := range files {
				path := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if content == "" {
					continue
				}
				if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, program := range []string{"bash", "basename", "cat", "dirname", "grep", "head", "jq", "sed"} {
				path, err := exec.LookPath(program)
				if err != nil {
					t.Fatal(err)
				}
				if program != tc.without {
					if err := os.Symlink(path, filepath.Join(dir, "bin", program)); err != nil {
						t.Fatal(err)
					}
				}
			}
			cmd := exec.Command(filepath.Join(examplesDir(t), "google-adk", "tool-server.sh"), tc.args...)
			// Not from the repository's root, which is where it builds.
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin"), "TMPDIR=" + dir, "HOME=" + dir, "CLUSTER=stub"}
			out, _ := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != tc.code || !strings.Contains(string(out), tc.want) {
				t.Errorf("exit code %d, want %d and %q:\n%s", code, tc.code, tc.want, out)
			}
			applied, _ := filepath.Glob(filepath.Join(dir, "applied-*"))
			if len(applied) != tc.applies {
				t.Fatalf("it applied %d files, want %d:\n%s", len(applied), tc.applies, out)
			}
			log, _ := os.ReadFile(filepath.Join(dir, "log"))
			for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
				if strings.HasPrefix(line, "kubectl ") && !strings.HasPrefix(line, "kubectl KUBECONFIG="+dir+"/assayd-quickstart-stub/kubeconfig --context kind-stub ") {
					t.Errorf("it used another cluster: %s", line)
				}
			}
			if tc.applies < 2 {
				return
			}
			root := filepath.Dir(examplesDir(t))
			if want := " build -t " + address + ":dev -f test/mcpserver/Dockerfile . \nattestations off: 1, from " + root + "\n"; !strings.Contains(string(log), want) {
				t.Errorf("the log has no %q:\n%s", want, log)
			}
			server, err := os.ReadFile(filepath.Join(dir, "applied-1"))
			if err != nil {
				t.Fatal(err)
			}
			if want := bytes.ReplaceAll(readFile(t, "google-adk/tool-server.yaml"), []byte("image: TOOL_IMAGE"), []byte("image: "+address+digest)); !bytes.Equal(server, want) {
				t.Errorf("it applied, as the tool server:\n%s", server)
			}
			data, err := os.ReadFile(filepath.Join(dir, "applied-2"))
			if err != nil {
				t.Fatal(err)
			}
			var approved, want map[string]any
			if err := json.Unmarshal(data, &approved); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(backend, &want); err != nil {
				t.Fatal(err)
			}
			want["metadata"].(map[string]any)["labels"] = map[string]any{"assayd.dev/tool-backend": "feed"}
			if !reflect.DeepEqual(approved, want) {
				t.Errorf("it applied, as the approval: %s", data)
			}
		})
	}
}

// The agent names the Backend, and the Backend the tool server's Service.
func TestTheToolBackendJoinsTheAgentToTheToolServer(t *testing.T) {
	var backend struct {
		Metadata struct{ Name, Namespace string }
		Spec     struct {
			MCP struct {
				Targets []struct {
					Static struct {
						Host string
						Port int32
					}
				}
			}
		}
	}
	if err := yaml.Unmarshal(readFile(t, "google-adk/tool-backend.yaml"), &backend); err != nil {
		t.Fatal(err)
	}
	docs := bytes.Split(readFile(t, "google-adk/tool-server.yaml"), []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("tool-server.yaml holds %d objects, want the Deployment and the Service", len(docs))
	}
	var server appsv1.Deployment
	var service corev1.Service
	if err := yaml.UnmarshalStrict(docs[0], &server); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(docs[1], &service); err != nil {
		t.Fatal(err)
	}
	if _, agent := decodeFolder(t, "google-adk"); len(agent.Spec.Tools) != 1 || agent.Spec.Tools[0].BackendRef.Name != backend.Metadata.Name {
		t.Errorf("agent.yaml's tools %+v do not name the Backend %q", agent.Spec.Tools, backend.Metadata.Name)
	}
	if len(backend.Spec.MCP.Targets) != 1 || len(service.Spec.Ports) != 1 {
		t.Fatalf("%d targets and %d ports, want one of each", len(backend.Spec.MCP.Targets), len(service.Spec.Ports))
	}
	target := backend.Spec.MCP.Targets[0].Static
	if want := service.Name + "." + service.Namespace + ".svc.cluster.local"; target.Host != want || target.Port != service.Spec.Ports[0].Port {
		t.Errorf("the Backend points at %s:%d, and the Service is %s:%d", target.Host, target.Port, want, service.Spec.Ports[0].Port)
	}
	if server.Namespace != service.Namespace || backend.Metadata.Namespace != service.Namespace {
		t.Errorf("the tool server, its Service and the Backend are in %q, %q and %q", server.Namespace, service.Namespace, backend.Metadata.Namespace)
	}
}
