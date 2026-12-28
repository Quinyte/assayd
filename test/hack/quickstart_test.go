// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package hack tests the hack/ scripts with stubbed external commands.
// These are behavioural tests following the stub pattern from test/examples.
package hack

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot walks up from the test file to find the repository root.
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for d := wd; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		if d == filepath.Dir(d) {
			t.Fatal("could not find repository root (no go.mod)")
		}
	}
}

// createFailClosedStubs creates stub scripts for all provisioning tools that
// log their invocation and exit with failure. This ensures tests fail if any
// provisioning command reaches a real tool.
func createFailClosedStubs(t *testing.T, tempDir string, logFile string) {
	t.Helper()
	tools := []string{"kind", "docker", "kubectl", "helm", "curl", "jq", "openssl"}
	for _, tool := range tools {
		stubScript := `#!/bin/bash
echo "STUB_CALLED: ` + tool + ` $*" >> "` + logFile + `"
exit 1
`
		if err := os.WriteFile(filepath.Join(tempDir, tool), []byte(stubScript), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Link system utilities needed by bash (including dirname/basename for lib.sh sourcing)
	for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm", "mkdir", "chmod", "printf", "date", "seq", "sleep", "kill", "wait", "tr", "wc", "mktemp", "shasum", "dirname", "basename"} {
		realPath, err := exec.LookPath(util)
		if err == nil {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}
}

// TestQuickstartDeleteSubset verifies B4a: after a partial delete, the retry
// deletes the surviving recorded node. The test also confirms that an
// unrecorded node ID is refused.
func TestQuickstartDeleteSubset(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	// Resolve bash path before modifying PATH.
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	// Set up fake commands in a temp directory.
	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "commands.log")

	// Known container IDs (full 64-char format like Docker uses).
	const (
		node1 = "aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111aaaa1111"
		node2 = "bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222bbbb2222"
		node3 = "cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333cccc3333" // unrecorded
	)

	// State dir simulating a quickstart that recorded two nodes.
	// The script constructs state_dir as ${TMPDIR}/assayd-quickstart-${CLUSTER}.
	cluster := "assayd-quickstart"
	tmpState := filepath.Join(tempDir, "state")
	if err := os.MkdirAll(tmpState, 0755); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(tmpState, "assayd-quickstart-"+cluster)

	// logCall appends a JSON array of arguments to the log file.
	logCallScript := `printf '[' >> "` + logFile + `"
first=1
for arg in "$@"; do
  if [[ $first -eq 0 ]]; then printf ',' >> "` + logFile + `"; fi
  first=0
  escaped=$(printf '%s' "$arg" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '"%s"' "$escaped" >> "` + logFile + `"
done
printf ']\n' >> "` + logFile + `"
`

	// writeFakes creates the fake commands. currentNodes is what docker ps returns.
	writeFakes := func(currentNodes string) {
		// docker: logs calls, simulates ps and rm.
		dockerScript := `#!/bin/bash
` + logCallScript + `
if [[ "$1" == "ps" ]]; then
  echo "` + currentNodes + `"
  exit 0
fi
if [[ "$1" == "rm" ]]; then
  exit 0
fi
if [[ "$1" == "info" ]]; then
  exit 0
fi
if [[ "$1" == "images" ]]; then
  echo "assayd-operator:quickstart-123-456"
  exit 0
fi
if [[ "$1" == "rmi" ]]; then
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(tempDir, "docker"), []byte(dockerScript), 0755); err != nil {
			t.Fatal(err)
		}

		// kind: needed for kind_nodes but delete_cluster doesn't call it directly.
		kindScript := `#!/bin/bash
` + logCallScript + `
exit 0
`
		if err := os.WriteFile(filepath.Join(tempDir, "kind"), []byte(kindScript), 0755); err != nil {
			t.Fatal(err)
		}

		// Other tools that might be checked.
		for _, tool := range []string{"kubectl", "helm", "jq", "openssl", "curl"} {
			stubScript := `#!/bin/bash
` + logCallScript + `
exit 0
`
			if err := os.WriteFile(filepath.Join(tempDir, tool), []byte(stubScript), 0755); err != nil {
				t.Fatal(err)
			}
		}

		// sort is needed by kind_nodes.
		sortPath, err := exec.LookPath("sort")
		if err == nil {
			_ = os.Symlink(sortPath, filepath.Join(tempDir, "sort"))
		}
		// grep, cat, sed, awk, dirname, basename needed by the script.
		for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "rm", "mkdir", "chmod", "printf", "date", "seq", "sleep", "kill", "wait", "dirname", "basename"} {
			realPath, err := exec.LookPath(util)
			if err == nil {
				_ = os.Symlink(realPath, filepath.Join(tempDir, util))
			}
		}
	}

	setupStateDir := func(nodes string) {
		// (Re)create state dir and owner file. Errors are ignored in test
		// setup because the test will fail later if the files aren't there.
		_ = os.RemoveAll(stateDir)
		_ = os.MkdirAll(stateDir, 0700)
		_ = os.WriteFile(filepath.Join(stateDir, "owner"), []byte(nodes), 0600)
		_ = os.WriteFile(filepath.Join(stateDir, "image"), []byte("assayd-operator:quickstart-123-456\n"), 0600)
	}

	runDelete := func() (string, error) {
		// Clear log.
		_ = os.WriteFile(logFile, nil, 0644)

		cmd := exec.Command(bashPath, scriptPath, "--delete")
		cmd.Env = []string{
			"PATH=" + tempDir,
			"TMPDIR=" + tmpState,
			"CLUSTER=" + cluster,
			"HOME=" + tempDir,
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	readLog := func() [][]string {
		data, _ := os.ReadFile(logFile)
		var calls [][]string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var args []string
			if err := json.Unmarshal([]byte(line), &args); err != nil {
				continue
			}
			calls = append(calls, args)
		}
		return calls
	}

	findDockerRm := func(calls [][]string) []string {
		var removed []string
		for _, call := range calls {
			if len(call) >= 2 && call[0] == "rm" {
				// docker rm -f -v <id>
				for i, arg := range call {
					if i > 0 && !strings.HasPrefix(arg, "-") && len(arg) == 64 {
						removed = append(removed, arg)
					}
				}
			}
		}
		return removed
	}

	// Test 1: Partial delete scenario - only node1 survives.
	t.Run("partial delete deletes survivor", func(t *testing.T) {
		// Setup: recorded node1+node2, but only node1 is currently running.
		setupStateDir(node1 + "\n" + node2 + "\n")
		writeFakes(node1) // docker ps returns only node1
		out, err := runDelete()
		if err != nil {
			t.Logf("output:\n%s", out)
			t.Fatalf("delete failed: %v", err)
		}

		calls := readLog()
		removed := findDockerRm(calls)
		if len(removed) != 1 || removed[0] != node1 {
			t.Errorf("expected to delete only %s, got %v", node1[:12], removed)
		}
	})

	// Test 2: Unrecorded node is refused.
	t.Run("unrecorded node refused", func(t *testing.T) {
		// Setup: recorded node1+node2, but docker shows node1+node3 (node3 unrecorded).
		setupStateDir(node1 + "\n" + node2 + "\n")
		writeFakes(node1 + "\n" + node3) // docker ps returns node1 and node3
		out, err := runDelete()
		if err == nil {
			t.Error("expected delete to fail for unrecorded node, but it succeeded")
		}

		// Should mention the unrecorded container.
		if !strings.Contains(out, "unrecorded") && !strings.Contains(out, node3[:12]) {
			t.Errorf("error message should mention unrecorded node; got:\n%s", out)
		}

		// Should NOT have deleted anything.
		calls := readLog()
		removed := findDockerRm(calls)
		if len(removed) > 0 {
			t.Errorf("should not delete when unrecorded node exists, but deleted: %v", removed)
		}
	})

	// Test 3: All recorded nodes present, delete both.
	t.Run("all recorded deleted", func(t *testing.T) {
		setupStateDir(node1 + "\n" + node2 + "\n")
		writeFakes(node1 + "\n" + node2) // docker ps returns both
		out, err := runDelete()
		if err != nil {
			t.Logf("output:\n%s", out)
			t.Fatalf("delete failed: %v", err)
		}

		calls := readLog()
		removed := findDockerRm(calls)
		if len(removed) != 2 {
			t.Errorf("expected to delete 2 nodes, got %d: %v", len(removed), removed)
		}
	})
}

// TestQuickstartArgParsing is a table-driven test for argument parsing.
// It verifies unknown args, too many args, help flags, and empty args.
func TestQuickstartArgParsing(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	type testCase struct {
		name         string
		args         []string
		wantSuccess  bool
		wantSubstr   string // expected substring in output
		wantExitCode int    // 0 means don't check
	}

	testCases := []testCase{
		// Unknown args
		{"unknown_--unknown", []string{"--unknown"}, false, "unknown", 2},
		{"unknown_--invalid-flag", []string{"--invalid-flag"}, false, "unknown", 2},
		{"unknown_foo", []string{"foo"}, false, "unknown", 2},
		{"unknown_-x", []string{"-x"}, false, "unknown", 2},
		{"empty_arg", []string{""}, false, "unknown", 2},
		// Too many args
		{"too_many_delete+unknown", []string{"--delete", "--unknown"}, false, "too many", 2},
		{"too_many_delete+help", []string{"--delete", "--help"}, false, "too many", 2},
		{"too_many_a_b_c", []string{"a", "b", "c"}, false, "too many", 2},
		// Help flags (success)
		{"help_-h", []string{"-h"}, true, "Usage:", 0},
		{"help_--help", []string{"--help"}, true, "Usage:", 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			logFile := filepath.Join(tempDir, "commands.log")
			createFailClosedStubs(t, tempDir, logFile)
			_ = os.WriteFile(logFile, nil, 0644)

			cmd := exec.Command(bashPath, append([]string{scriptPath}, tc.args...)...)
			cmd.Env = []string{"PATH=" + tempDir, "TMPDIR=" + tempDir, "HOME=" + tempDir}
			out, err := cmd.CombinedOutput()

			if tc.wantSuccess {
				if err != nil {
					t.Errorf("expected success, got: %v\n%s", err, out)
				}
			} else {
				if err == nil {
					t.Errorf("expected failure, got success; output:\n%s", out)
				}
				if tc.wantExitCode != 0 {
					if exitErr, ok := err.(*exec.ExitError); ok {
						if exitErr.ExitCode() != tc.wantExitCode {
							t.Errorf("exit code = %d, want %d", exitErr.ExitCode(), tc.wantExitCode)
						}
					}
				}
			}

			if !strings.Contains(string(out), tc.wantSubstr) {
				t.Errorf("output should contain %q; got:\n%s", tc.wantSubstr, out)
			}

			// No provisioning commands should have run.
			logData, _ := os.ReadFile(logFile)
			if len(logData) > 0 {
				t.Errorf("provisioning command ran: %s", logData)
			}
		})
	}
}

// quickstartStubScript returns a stub script that handles all external commands
// the quickstart script calls. It logs argv to a file and returns minimal output
// each command expects.
// Environment variables:
//
//	STUB_CURL_FAIL=1: curl writes partial response then exits 28
//	STUB_HEADER_INTERRUPT=1: simulate interrupted header write (triggers cleanup)
//	STUB_DOCKER_DOWN=1: `docker info` and `kind create` fail as they do with the daemon stopped
//	STUB_REGISTRY_EXISTS=1: a container with the local registry's name is there already
//	STUB_BUSY_PORTS="5001 5002": `docker start` fails for a registry on one of these ports
func quickstartStubScript(logFile, stateDir, pidFile string) string {
	return fmt.Sprintf(`#!/bin/bash
# Unified stub for quickstart.sh testing. Dispatches on basename and argv.
set -euo pipefail

LOG=%q
STATE=%q
PID_FILE=%q
tool="$(basename "$0")"

# Log call as JSON
printf '["%%s"' "$tool" >> "$LOG"
for arg in "$@"; do
  escaped=$(printf '%%s' "$arg" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf ',"%%s"' "$escaped" >> "$LOG"
done
printf ']\n' >> "$LOG"

case "$tool" in
  docker)
    case "$1" in
      ps) echo "stub-container-id-1234567890abcdef" ;;
      rm|rmi) exit 0 ;;
      info)
        # STUB_DOCKER_DOWN=1: installed, but the daemon does not answer.
        if [[ "${STUB_DOCKER_DOWN:-}" == "1" ]]; then
          # Real docker prints its client block on stdout even when it fails.
          echo "Client: Docker Engine - Community"
          echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2
          exit 1
        fi
        exit 0
        ;;
      images) echo "assayd-operator:quickstart-stub" ;;
      version) echo '{"Server":{"Arch":"amd64"}}' ;;
      pull) exit 0 ;;
      save) exit 0 ;;
      build) exit 0 ;;
      container) [[ "${STUB_REGISTRY_EXISTS:-}" == "1" ]] || exit 1 ;;
      create)
        # The ID carries the port, so that start knows which one it is for.
        for arg in "$@"; do
          if [[ "$arg" == 127.0.0.1:*:5000 ]]; then
            port="${arg#127.0.0.1:}"
            echo "registry-on-${port%%:5000}"
          fi
        done
        ;;
      start)
        if [[ " ${STUB_BUSY_PORTS:-} " == *" ${2#registry-on-} "* ]]; then
          echo "Error response from daemon: Bind for 127.0.0.1:${2#registry-on-} failed: port is already allocated" >&2
          exit 1
        fi
        ;;
      exec)
        # docker exec -i NODE sh -c SCRIPT sh DIR, with the file on stdin
        cat > "$LOG.hosts.$3$(tr / _ <<< "${!#}")"
        ;;
    esac
    ;;
  kind)
    case "$1" in
      get) echo "" ;;  # no existing clusters
      create)
        # With the daemon down kind cannot make its node container, which is
        # where an unguarded run used to fail.
        if [[ "${STUB_DOCKER_DOWN:-}" == "1" ]]; then
          echo "ERROR: failed to create cluster: failed to list nodes: command \"docker ps\" failed" >&2
          exit 1
        fi
        # Create the kubeconfig file kind would create
        for ((i=1; i<=$#; i++)); do
          if [[ "${!i}" == "--kubeconfig" ]]; then
            j=$((i+1))
            mkdir -p "$(dirname "${!j}")"
            echo "apiVersion: v1" > "${!j}"
            echo "kind: Config" >> "${!j}"
            echo "clusters: [{name: stub-test}]" >> "${!j}"
            chmod 600 "${!j}"
          fi
          if [[ "${!i}" == "--config" ]]; then
            cat > "$LOG.kind-config"
          fi
        done
        exit 0
        ;;
      load) exit 0 ;;
    esac
    ;;
  kubectl)
    # kubectl apply/wait/get/rollout/port-forward
    if [[ "$*" == *"config current-context"* ]]; then
      echo "stub-context"
    elif [[ "$*" == *"port-forward"* ]]; then
      # Write the forwarding message to the log file the script reads
      pf_log="${STATE}/port-forward.log"
      echo "Forwarding from 127.0.0.1:18080 -> 8080" > "$pf_log"
      # Write our PID so the test can verify cleanup
      echo "$$" > "${PID_FILE}"
      # exec sleep so this PID is what the script tracks and kills
      exec sleep 3600
    elif [[ "$*" == *"get httproute"* ]]; then
      echo "echo.example.test"
    elif [[ "$*" == *"get agent"*"-o jsonpath"* ]]; then
      if [[ "$*" == *"phase"* ]]; then echo "Held"; fi
      if [[ "$*" == *"GatesPassed"* ]]; then echo "False/EvalFailed"; fi
    elif [[ "$*" == *"wait"* ]] || [[ "$*" == *"apply"* ]] || [[ "$*" == *"rollout"* ]]; then
      exit 0
    fi
    ;;
  helm)
    exit 0
    ;;
  curl)
    # Find -o arg for response file
    resp_file=""
    for ((i=1; i<=$#; i++)); do
      if [[ "${!i}" == "-o" ]]; then
        j=$((i+1))
        resp_file="${!j}"
      fi
    done
    # Check STUB_CURL_FAIL - writes partial response then exits 28 (timeout)
    if [[ "${STUB_CURL_FAIL:-}" == "1" ]]; then
      # Write a partial response file (simulates network timeout mid-transfer)
      if [[ -n "$resp_file" ]]; then
        echo '{"partial":' > "$resp_file"
      fi
      exit 28  # curl timeout
    fi
    # Write response body
    if [[ -n "$resp_file" ]]; then
      echo '{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":"echo: hello"}]}]}}' > "$resp_file"
    fi
    # Print HTTP code (last thing curl -w prints)
    echo -n "200"
    ;;
  jq)
    # Parse JSON from stdin
    if [[ "$1" == "-r" ]]; then
      case "$2" in
        ".task.status.state"*) echo "TASK_STATE_COMPLETED" ;;
        ".task.artifacts"*) echo "echo: hello" ;;
        *) cat ;;
      esac
    else
      cat
    fi
    ;;
  openssl)
    if [[ "$1" == "rand" ]]; then
      echo "deadbeefcafe1234567890abcdef1234567890abcdef1234567890abcdef1234"
    elif [[ "$1" == "dgst" ]]; then
      # Return a fixed hash
      echo "SHA2-256(stdin)= d6468a4a3b1987b2675ef2112ad8b77b1b2a21afaa53efd5019973eab31a0b6c"
    fi
    ;;
  make|go)
    exit 0
    ;;
  *)
    echo "STUB ERROR: unknown command $tool" >&2
    exit 97
    ;;
esac
exit 0
`, logFile, stateDir, pidFile)
}

// TestQuickstartStubbedRun runs the REAL quickstart.sh through its main path
// with all external tools stubbed. This kills M10 (kubeconfig in cleanup list),
// M11 (trap removed), M20 (response cleanup registration removed).
// Three cases: success, curl failure (exit 28), and interrupted header write.
func TestQuickstartStubbedRun(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	type testCase struct {
		name            string
		curlFail        bool
		headerInterrupt bool
		wantSuccess     bool
	}

	testCases := []testCase{
		{"success", false, false, true},
		{"curl_failure", true, false, false},
		{"header_write_interrupted", false, true, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			logFile := filepath.Join(tempDir, "stub.log")
			pidFile := filepath.Join(tempDir, "pf.pid")
			_ = os.WriteFile(logFile, nil, 0644)

			// State dir where quickstart.sh will create assayd-quickstart-<cluster>
			tmpState := filepath.Join(tempDir, "state")
			_ = os.MkdirAll(tmpState, 0755)
			stateDir := filepath.Join(tmpState, "assayd-quickstart-stub-test")

			// Create the unified stub and symlink all tools to it
			stubScript := quickstartStubScript(logFile, stateDir, pidFile)
			stubPath := filepath.Join(tempDir, "stub")
			if err := os.WriteFile(stubPath, []byte(stubScript), 0755); err != nil {
				t.Fatal(err)
			}

			// Symlink all tools to the stub
			tools := []string{"docker", "kind", "kubectl", "helm", "curl", "jq", "openssl", "make", "go"}
			for _, tool := range tools {
				if err := os.Symlink(stubPath, filepath.Join(tempDir, tool)); err != nil {
					t.Fatal(err)
				}
			}

			// Symlink real utilities the script needs (excluding printf for headerInterrupt case)
			utils := []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm",
				"mkdir", "date", "seq", "sleep", "kill", "wait",
				"tr", "wc", "mktemp", "basename", "dirname", "touch", "tee", "cut"}
			for _, util := range utils {
				realPath, _ := exec.LookPath(util)
				if realPath != "" {
					_ = os.Symlink(realPath, filepath.Join(tempDir, util))
				}
			}

			if realChmod, _ := exec.LookPath("chmod"); realChmod != "" {
				_ = os.Symlink(realChmod, filepath.Join(tempDir, "chmod"))
			}
			// For headerInterrupt, a BASH_ENV file overrides printf: on the
			// auth-header write it writes part of the header and fails, the
			// directory still writable. Cleanup must remove the partial file.
			faultMarker := filepath.Join(tempDir, "write-fault-ran")
			bashEnv := filepath.Join(tempDir, "bash-env")
			if tc.headerInterrupt {
				override := fmt.Sprintf("printf() { if [[ \"$1\" == 'Authorization: Bearer %%s' ]]; then : > %q; builtin printf 'Authorization: Bea'; return 1; fi; builtin printf \"$@\"; }\n", faultMarker)
				if err := os.WriteFile(bashEnv, []byte(override), 0644); err != nil {
					t.Fatal(err)
				}
			}

			// printf: always real (redirections are handled by shell, not by the command)
			realPath, _ := exec.LookPath("printf")
			if realPath != "" {
				_ = os.Symlink(realPath, filepath.Join(tempDir, "printf"))
			}

			// Create fake examples/api-key.sh that returns a key
			examplesDir := filepath.Join(tempDir, "examples")
			_ = os.MkdirAll(examplesDir, 0755)
			apiKeyScript := `#!/bin/bash
echo "API Key (save this — it is not stored anywhere):"
echo "  deadbeefcafe1234567890abcdef1234567890abcdef1234567890abcdef1234"
echo ""
echo "To revoke this key:"
echo "  kubectl patch ..."
`
			_ = os.WriteFile(filepath.Join(examplesDir, "api-key.sh"), []byte(apiKeyScript), 0755)

			// Create fake examples/*.yaml
			_ = os.WriteFile(filepath.Join(examplesDir, "echo-suite.yaml"), []byte("kind: EvalSuite"), 0644)
			_ = os.WriteFile(filepath.Join(examplesDir, "echo-agent.yaml"), []byte("kind: Agent"), 0644)
			_ = os.WriteFile(filepath.Join(examplesDir, "bad-revision.yaml"), []byte("kind: Agent"), 0644)

			// Create fake charts/assayd/
			chartsDir := filepath.Join(tempDir, "charts", "assayd", "crds")
			_ = os.MkdirAll(chartsDir, 0755)
			_ = os.WriteFile(filepath.Join(tempDir, "charts", "assayd", "values-quickstart.yaml"), []byte(""), 0644)
			_ = os.WriteFile(filepath.Join(chartsDir, "crd.yaml"), []byte("kind: CustomResourceDefinition"), 0644)

			// Create fake Dockerfile
			_ = os.WriteFile(filepath.Join(tempDir, "Dockerfile"), []byte("FROM scratch"), 0644)

			env := []string{
				"PATH=" + tempDir,
				"TMPDIR=" + tmpState,
				"HOME=" + tempDir,
				"CLUSTER=stub-test",
			}
			if tc.curlFail {
				env = append(env, "STUB_CURL_FAIL=1")
			}
			if tc.headerInterrupt {
				env = append(env, "BASH_ENV="+bashEnv)
			}

			cmd := exec.Command(bashPath, scriptPath)
			cmd.Dir = tempDir
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()

			// Assert success/failure based on test case
			if tc.wantSuccess {
				if runErr != nil {
					t.Fatalf("script failed: %v\n%s", runErr, out)
				}
				if !strings.Contains(string(out), "QUICKSTART COMPLETE") {
					t.Errorf("expected QUICKSTART COMPLETE; got:\n%s", out)
				}
			} else {
				if runErr == nil {
					t.Errorf("script should fail; output:\n%s", out)
				}
				// Verify exit 28 propagates for curl failure
				if tc.curlFail {
					if exitErr, ok := runErr.(*exec.ExitError); ok {
						// Script transforms curl exit 28 to its own failure
						if exitErr.ExitCode() == 0 {
							t.Error("curl failure should cause non-zero exit")
						}
					}
				}
			}

			// Assert cleanup behavior (runs on both success and failure via trap)
			// 1. Auth-header should be GONE (M11 mutation: trap removed)
			// For headerInterrupt: even partial files must be removed (registration before write)
			if tc.headerInterrupt {
				if _, err := os.Stat(faultMarker); err != nil {
					t.Fatal("the injected write fault did not run, so this case proves nothing")
				}
			}
			authHeader := filepath.Join(stateDir, "auth-header")
			if _, err := os.Stat(authHeader); !os.IsNotExist(err) {
				if tc.headerInterrupt {
					// Read the partial content to show what was left
					data, _ := os.ReadFile(authHeader)
					t.Errorf("partial auth-header should be removed by cleanup (registration BEFORE write); found: %q", data)
				} else {
					t.Error("auth-header should be removed by cleanup trap")
				}
			}

			// 2. Response files (response-*.json) should be GONE (M20 mutation: cleanup registration removed)
			// This includes partial response files from curl timeout
			matches, _ := filepath.Glob(filepath.Join(stateDir, "response-*.json"))
			if len(matches) > 0 {
				t.Errorf("response files should be removed by cleanup (M20 mutation test); found: %v", matches)
			}

			// 3. Kubeconfig and owner should REMAIN (M10 mutation: kubeconfig in cleanup list)
			kubeconfig := filepath.Join(stateDir, "kubeconfig")
			if _, err := os.Stat(kubeconfig); os.IsNotExist(err) {
				t.Error("kubeconfig should remain after cleanup (M10 mutation test)")
			}

			owner := filepath.Join(stateDir, "owner")
			if _, err := os.Stat(owner); os.IsNotExist(err) {
				t.Error("owner should remain after cleanup")
			}

			// 4. Verify port-forward stub process was cleaned up
			if pidData, err := os.ReadFile(pidFile); err == nil {
				pid := strings.TrimSpace(string(pidData))
				if pid != "" {
					// Check if process is still running
					checkCmd := exec.Command("kill", "-0", pid)
					if checkCmd.Run() == nil {
						t.Errorf("orphaned stub process %s still running after cleanup", pid)
						// Clean it up
						_ = exec.Command("kill", "-9", pid).Run()
					}
				}
			}

			// 5. Verify curl argv from log
			logData, _ := os.ReadFile(logFile)
			logLines := strings.Split(string(logData), "\n")

			var curlCalls [][]string
			for _, line := range logLines {
				if line == "" {
					continue
				}
				var args []string
				if err := json.Unmarshal([]byte(line), &args); err != nil {
					continue
				}
				if len(args) > 0 && args[0] == "curl" {
					curlCalls = append(curlCalls, args)
				}
			}

			for _, call := range curlCalls {
				joined := strings.Join(call, " ")

				// Must have --max-time
				if !strings.Contains(joined, "--max-time") {
					t.Errorf("curl call missing --max-time: %v", call)
				}

				// Must have -H @<file> (header file)
				hasHeaderFile := false
				for _, arg := range call {
					if strings.HasPrefix(arg, "@") {
						hasHeaderFile = true
						break
					}
				}
				if !hasHeaderFile {
					t.Errorf("curl call missing header file (-H @...): %v", call)
				}

				// Must NOT contain the actual key in argv
				for _, arg := range call {
					if strings.Contains(arg, "deadbeefcafe") && !strings.HasPrefix(arg, "@") {
						t.Errorf("curl argv contains API key (should use header file): %v", call)
					}
				}
			}
		})
	}
}

// TestQuickstartStopsWhenDockerIsNotRunning covers #347. Docker installed but
// stopped used to get past check_tools, fail in `kind create cluster`, and
// leave the state directory behind, so the next run refused to start until the
// reader removed it by hand.
//
// The run must stop BEFORE it creates anything, say what to do, and leave
// nothing that blocks the next run. The second half of the test is that next
// run, with the daemon answering again and no cleanup in between.
func TestQuickstartStopsWhenDockerIsNotRunning(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "stub.log")
	pidFile := filepath.Join(tempDir, "pf.pid")
	tmpState := filepath.Join(tempDir, "state")
	stateDir := filepath.Join(tmpState, "assayd-quickstart-stub-test")
	mustWrite := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(logFile, "", 0644)
	if err := os.MkdirAll(tmpState, 0755); err != nil {
		t.Fatal(err)
	}

	stubPath := filepath.Join(tempDir, "stub")
	mustWrite(stubPath, quickstartStubScript(logFile, stateDir, pidFile), 0755)
	for _, tool := range []string{"docker", "kind", "kubectl", "helm", "curl", "jq", "openssl", "make", "go"} {
		if err := os.Symlink(stubPath, filepath.Join(tempDir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm",
		"mkdir", "date", "seq", "sleep", "kill", "wait", "tr", "wc", "mktemp", "basename",
		"dirname", "touch", "tee", "cut", "chmod", "printf"} {
		if realPath, _ := exec.LookPath(util); realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}
	// What the second, successful run reads from its working directory.
	mustWrite(filepath.Join(tempDir, "examples", "api-key.sh"), `#!/bin/bash
echo "API Key (save this — it is not stored anywhere):"
echo "  deadbeefcafe1234567890abcdef1234567890abcdef1234567890abcdef1234"
`, 0755)
	mustWrite(filepath.Join(tempDir, "examples", "echo-suite.yaml"), "kind: EvalSuite", 0644)
	mustWrite(filepath.Join(tempDir, "examples", "echo-agent.yaml"), "kind: Agent", 0644)
	mustWrite(filepath.Join(tempDir, "examples", "bad-revision.yaml"), "kind: Agent", 0644)
	mustWrite(filepath.Join(tempDir, "charts", "assayd", "values-quickstart.yaml"), "", 0644)
	mustWrite(filepath.Join(tempDir, "charts", "assayd", "crds", "crd.yaml"), "kind: CustomResourceDefinition", 0644)
	mustWrite(filepath.Join(tempDir, "Dockerfile"), "FROM scratch", 0644)

	// The stand-in port-forward of the second run must not outlive the test,
	// whichever assertion ends it.
	t.Cleanup(func() {
		if pidData, err := os.ReadFile(pidFile); err == nil {
			if pid := strings.TrimSpace(string(pidData)); pid != "" {
				_ = exec.Command("kill", "-9", pid).Run()
			}
		}
	})

	run := func(dockerDown bool) (stdout, stderr string, err error) {
		env := []string{"PATH=" + tempDir, "TMPDIR=" + tmpState, "HOME=" + tempDir, "CLUSTER=stub-test"}
		if dockerDown {
			env = append(env, "STUB_DOCKER_DOWN=1")
		}
		var outBuf, errBuf strings.Builder
		cmd := exec.Command(bashPath, scriptPath)
		cmd.Dir = tempDir
		cmd.Env = env
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}

	// 1. Docker installed, daemon stopped.
	stdout, out, runErr := run(true)
	exitErr, ok := runErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("with Docker stopped the quickstart must exit 1; got %v\nstdout:\n%s\nstderr:\n%s", runErr, stdout, out)
	}
	// The whole message is an error, so it goes to stderr and nothing to stdout.
	if stdout != "" {
		t.Errorf("an error belongs on stderr; stdout had:\n%s", stdout)
	}
	// docker's stdout (its client block) is not part of the reason it failed.
	if strings.Contains(out, "Client:") {
		t.Errorf("docker's stdout leaked into the message; got:\n%s", out)
	}
	for _, want := range []string{"Docker", "not running", "Start Docker", "try again", "Nothing was created."} {
		if !strings.Contains(out, want) {
			t.Errorf("the message should tell the reader to start Docker and try again; missing %q in:\n%s", want, out)
		}
	}
	// It names its evidence: what docker itself said.
	if !strings.Contains(out, "Cannot connect to the Docker daemon") {
		t.Errorf("the message should carry docker's own error; got:\n%s", out)
	}
	// Nothing exists to delete, so it must not send the reader off to clean up.
	if strings.Contains(out, "To delete the cluster") {
		t.Errorf("no cluster was created, so the delete instructions are wrong here; got:\n%s", out)
	}
	// Nothing was created: no state directory, and no tool ran past the probe.
	if _, err := os.Lstat(stateDir); !os.IsNotExist(err) {
		t.Errorf("state directory %s was left behind (stat err: %v); the next run would refuse to start", stateDir, err)
	}
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(logData), "[\"docker\",\"info\"]\n"; got != want {
		t.Errorf("the run must stop at the Docker probe, before any other tool;\n got calls:\n%s want:\n%s", got, want)
	}

	// 2. The reader starts Docker and runs it again, with no cleanup.
	stdout, out, runErr = run(false)
	if runErr != nil {
		t.Fatalf("the run after Docker was started must work without a cleanup: %v\nstdout:\n%s\nstderr:\n%s", runErr, stdout, out)
	}
	if !strings.Contains(stdout, "QUICKSTART COMPLETE") {
		t.Errorf("expected QUICKSTART COMPLETE on the second run; got:\n%s", stdout)
	}
}

// A machine with no docker at all is told the tool is missing, not that Docker
// is "installed but not running": the tool check runs before the daemon probe.
func TestQuickstartMissingDockerIsNotReportedAsStopped(t *testing.T) {
	scriptPath := filepath.Join(repoRoot(t), "hack", "quickstart.sh")
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}
	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "commands.log")
	createFailClosedStubs(t, tempDir, logFile)
	if err := os.Remove(filepath.Join(tempDir, "docker")); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bashPath, scriptPath)
	cmd.Env = []string{"PATH=" + tempDir, "TMPDIR=" + tempDir, "HOME=" + tempDir, "CLUSTER=stub-test"}
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("expected failure with docker missing; got:\n%s", out)
	}
	if !strings.Contains(string(out), "required tools not found: docker") {
		t.Errorf("the message should name the missing tool; got:\n%s", out)
	}
	if strings.Contains(string(out), "not running") {
		t.Errorf("docker is absent, not stopped; got:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(tempDir, "assayd-quickstart-stub-test")); !os.IsNotExist(err) {
		t.Errorf("a state directory was created although a tool is missing (stat err: %v)", err)
	}
}
