// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The quickstart runs a local image registry for examples/try.sh. These rows
// run the real script against the stub of quickstart_test.go: what a cluster
// cannot show is a busy port, a leftover container, and what is removed.

const registryName = "stub-test-registry"

type stubbedQuickstart struct {
	dir, stateDir, log string
}

func newStubbedQuickstart(t *testing.T) stubbedQuickstart {
	t.Helper()
	dir := t.TempDir()
	q := stubbedQuickstart{
		dir:      dir,
		stateDir: filepath.Join(dir, "state", "assayd-quickstart-stub-test"),
		log:      filepath.Join(dir, "stub.log"),
	}
	pidFile := filepath.Join(dir, "pf.pid")
	for path, content := range map[string]string{
		"stub.log": "",
		"stub":     quickstartStubScript(q.log, q.stateDir, pidFile),
		"examples/api-key.sh": "#!/bin/bash\necho 'API Key (save this — it is not stored anywhere):'\n" +
			"echo '  deadbeefcafe1234567890abcdef1234567890abcdef1234567890abcdef1234'\n",
		"examples/echo-suite.yaml":             "kind: EvalSuite",
		"examples/echo-agent.yaml":             "kind: Agent",
		"examples/bad-revision.yaml":           "kind: Agent",
		"charts/assayd/values-quickstart.yaml": "",
		"charts/assayd/crds/crd.yaml":          "kind: CustomResourceDefinition",
		"Dockerfile":                           "FROM scratch",
		"state/.keep":                          "",
	} {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"docker", "kind", "kubectl", "helm", "curl", "jq", "openssl", "make", "go"} {
		if err := os.Symlink(filepath.Join(dir, "stub"), filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm", "mkdir", "date", "seq",
		"sleep", "kill", "tr", "wc", "mktemp", "basename", "dirname", "touch", "tee", "cut", "chmod", "printf"} {
		if real, err := exec.LookPath(util); err == nil {
			_ = os.Symlink(real, filepath.Join(dir, util))
		}
	}
	t.Cleanup(func() {
		if pid, err := os.ReadFile(pidFile); err == nil {
			_ = exec.Command("kill", "-9", strings.TrimSpace(string(pid))).Run()
		}
	})
	return q
}

func (q stubbedQuickstart) run(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, append([]string{filepath.Join(repoRoot(t), "hack", "quickstart.sh")}, args...)...)
	cmd.Dir = q.dir
	cmd.Env = append([]string{"PATH=" + q.dir, "TMPDIR=" + filepath.Dir(q.stateDir), "HOME=" + q.dir, "CLUSTER=stub-test"}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// calls returns the argv of every stubbed command, in order.
func (q stubbedQuickstart) calls(t *testing.T) []string {
	t.Helper()
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(q.read(t, q.log)), "\n") {
		var argv []string
		// A few helm arguments hold a line break, which the stub does not encode.
		if json.Unmarshal([]byte(line), &argv) == nil {
			calls = append(calls, strings.Join(argv, " "))
		}
	}
	return calls
}

func (q stubbedQuickstart) read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func createRegistryCall(port int) string {
	return fmt.Sprintf("docker create --name %s --network kind --restart=unless-stopped -p 127.0.0.1:%d:5000 ", registryName, port)
}

func TestQuickstartStartsALocalRegistry(t *testing.T) {
	for name, tc := range map[string]struct {
		busy string
		port int
	}{
		"first port":         {"", 5001},
		"two ports are busy": {"5001 5002", 5003},
		"only the last one":  {"5001 5002 5003 5004 5005 5006 5007 5008 5009", 5010},
	} {
		t.Run(name, func(t *testing.T) {
			q := newStubbedQuickstart(t)
			out, err := q.run(t, []string{"STUB_BUSY_PORTS=" + tc.busy})
			if err != nil {
				t.Fatalf("the quickstart failed: %v\n%s", err, out)
			}
			calls := q.calls(t)

			// A reader whose first run ends with an agent that is held is told that it
			// is meant to be, and what to do next.
			for _, want := range []string{"so echo reads Held. That is meant to happen", "examples/echo.md", "  ./examples/try.sh examples/my-agent\n"} {
				if _, ending, _ := strings.Cut(out, "QUICKSTART COMPLETE"); !strings.Contains(ending, want) {
					t.Errorf("the ending does not say %q:\n%s", want, ending)
				}
			}

			// Reachable from this machine only, on kind's network, by digest.
			create := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, createRegistryCall(tc.port)) })
			if create < 0 || !strings.Contains(calls[create], "@sha256:") {
				t.Fatalf("no registry was created on port %d as %q, pinned by digest:\n%s",
					tc.port, createRegistryCall(tc.port), strings.Join(calls, "\n"))
			}
			// kind makes its Docker network with the cluster.
			if cluster := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "kind create cluster") }); cluster < 0 || cluster > create {
				t.Errorf("the registry was created before the cluster")
			}

			// What --delete and examples/try.sh read.
			if got, want := q.read(t, filepath.Join(q.stateDir, "registry")), fmt.Sprintf("registry-on-%d\n", tc.port); got != want {
				t.Errorf("recorded registry %q, want %q", got, want)
			}
			address := fmt.Sprintf("localhost:%d", tc.port)
			if got := q.read(t, filepath.Join(q.stateDir, "registry-address")); got != address+"\n" {
				t.Errorf("recorded address %q, want %q", got, address)
			}
			// containerd on the node takes localhost:PORT to mean the registry.
			if got, want := q.read(t, q.log+".hosts.stub-container-id-1234567890abcdef_etc_containerd_certs.d_"+address),
				"[host.\"http://"+registryName+":5000\"]\n"; got != want {
				t.Errorf("the node's hosts.toml is %q, want %q", got, want)
			}

			// containerd before 2.2 reads that file only if it is told to.
			var cluster struct{ ContainerdConfigPatches []string }
			if err := yaml.Unmarshal([]byte(q.read(t, q.log+".kind-config")), &cluster); err != nil {
				t.Fatal(err)
			}
			if patches := strings.Join(cluster.ContainerdConfigPatches, "\n"); !strings.Contains(patches, `config_path = "/etc/containerd/certs.d"`) {
				t.Errorf("containerd is not told where the file is: %q", patches)
			}

			// A container that could not start is gone before the next is made.
			for _, port := range strings.Fields(tc.busy) {
				if !slices.Contains(calls, "docker rm -f -v registry-on-"+port) {
					t.Errorf("the container for the busy port %s was left behind", port)
				}
			}
			if slices.Contains(calls, fmt.Sprintf("docker rm -f -v registry-on-%d", tc.port)) {
				t.Errorf("the running registry was removed")
			}
		})
	}
}

func TestQuickstartStopsWhenNoRegistryPortIsFree(t *testing.T) {
	q := newStubbedQuickstart(t)
	out, err := q.run(t, []string{"STUB_BUSY_PORTS=5001 5002 5003 5004 5005 5006 5007 5008 5009 5010"})
	if err == nil {
		t.Fatalf("the quickstart went on without a registry:\n%s", out)
	}
	for _, want := range []string{"any port from 5001 to 5010", "Bind for 127.0.0.1:5010 failed: port is already allocated"} {
		if !strings.Contains(out, want) {
			t.Errorf("the message does not say %q:\n%s", want, out)
		}
	}
	for _, file := range []string{"registry", "registry-address"} {
		if _, err := os.Stat(filepath.Join(q.stateDir, file)); !os.IsNotExist(err) {
			t.Errorf("%s is recorded, and there is no registry (%v)", file, err)
		}
	}
}

// examples/try.sh takes the address to mean that the quickstart finished. A run
// that fails later must not leave it, and --delete still needs the container.
func TestQuickstartThatFailsLeavesNoRegistryAddress(t *testing.T) {
	q := newStubbedQuickstart(t)
	if out, err := q.run(t, []string{"STUB_CURL_FAIL=1"}); err == nil {
		t.Fatalf("the quickstart did not fail:\n%s", out)
	}
	if got := q.read(t, filepath.Join(q.stateDir, "registry")); got != "registry-on-5001\n" {
		t.Errorf("recorded registry %q, and --delete needs it", got)
	}
	if _, err := os.Stat(filepath.Join(q.stateDir, "registry-address")); !os.IsNotExist(err) {
		t.Errorf("the address is recorded, and the quickstart did not finish (%v)", err)
	}
}

// A container left by an earlier run would fail `docker create` after the
// cluster is made. The run says so before it makes anything.
func TestQuickstartRefusesALeftoverRegistryFirst(t *testing.T) {
	q := newStubbedQuickstart(t)
	out, err := q.run(t, []string{"STUB_REGISTRY_EXISTS=1"})
	if err == nil {
		t.Fatalf("the quickstart went on:\n%s", out)
	}
	if want := "docker rm -f -v " + registryName; !strings.Contains(out, want) {
		t.Errorf("the message does not give the way out, %q:\n%s", want, out)
	}
	for _, call := range q.calls(t) {
		if strings.HasPrefix(call, "kind create") || strings.HasPrefix(call, "docker create") || strings.HasPrefix(call, "docker rm") {
			t.Errorf("it ran %q", call)
		}
	}
	if _, err := os.Stat(q.stateDir); !os.IsNotExist(err) {
		t.Errorf("it left its state directory, which refuses the next run (%v)", err)
	}
}

// --delete removes the registry by the ID the run recorded, never by its name.
func TestQuickstartDeletesOnlyItsOwnRegistry(t *testing.T) {
	const node, registry = "aaaa1111aaaa1111", "bbbb2222bbbb2222"
	for name, tc := range map[string]struct {
		recorded, present, rmFails string
		wantRemoved, wantGone      bool
		wantText                   string
	}{
		"recorded and there":   {recorded: registry, present: registry, wantRemoved: true, wantGone: true, wantText: "removed registry container bbbb2222bbbb"},
		"recorded and gone":    {recorded: registry, wantGone: true, wantText: "registry bbbb2222bbbb does not exist"},
		"none recorded":        {present: registry, wantGone: true},
		"it cannot be removed": {recorded: registry, present: registry, rmFails: registry, wantRemoved: true, wantText: "failed to remove registry container bbbb2222bbbb"},
	} {
		t.Run(name, func(t *testing.T) {
			q := newStubbedQuickstart(t)
			if err := os.MkdirAll(q.stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			records := map[string]string{"owner": node + "\n"}
			if tc.recorded != "" {
				records["registry"] = tc.recorded + "\n"
			}
			for file, content := range records {
				if err := os.WriteFile(filepath.Join(q.stateDir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// `docker ps` filters by the cluster's label or by an ID.
			docker := `#!/bin/bash
printf '["docker"' >> "` + q.log + `"; printf ',"%s"' "$@" >> "` + q.log + `"; echo ']' >> "` + q.log + `"
case "$*" in
  ps*"id=` + tc.present + `"*) [[ -n "` + tc.present + `" ]] && echo "` + tc.present + `"; exit 0 ;;
  ps*"id="*) exit 0 ;;
  ps*) echo "` + node + `" ;;
  "rm -f -v ` + tc.rmFails + `") [[ -z "` + tc.rmFails + `" ]] || exit 1 ;;
esac
`
			if err := os.Remove(filepath.Join(q.dir, "docker")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(q.dir, "docker"), []byte(docker), 0o755); err != nil {
				t.Fatal(err)
			}

			out, err := q.run(t, nil, "--delete")
			if (err == nil) != tc.wantGone {
				t.Errorf("--delete returned %v:\n%s", err, out)
			}
			if !strings.Contains(out, tc.wantText) {
				t.Errorf("the output does not say %q:\n%s", tc.wantText, out)
			}
			if got := slices.Contains(q.calls(t), "docker rm -f -v "+registry); got != tc.wantRemoved {
				t.Errorf("`docker rm` of the registry: %v, want %v", got, tc.wantRemoved)
			}
			// The records stay until everything they name is gone.
			if _, err := os.Stat(q.stateDir); os.IsNotExist(err) != tc.wantGone {
				t.Errorf("state directory gone: %v, want %v", os.IsNotExist(err), tc.wantGone)
			}
		})
	}
}
