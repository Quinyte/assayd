// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package hack tests the hack/ scripts with stubbed external commands.
// These are behavioural tests following the stub pattern from test/examples.
package hack

import (
	"encoding/json"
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
		// grep, cat, sed, awk needed by the script.
		for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "rm", "mkdir", "chmod", "printf", "date", "seq", "sleep", "kill", "wait"} {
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
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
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

// TestQuickstartUnknownArg verifies B4b: unknown arguments exit non-zero
// before any provisioning command runs.
func TestQuickstartUnknownArg(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "commands.log")

	// Create fake provisioning tools that log their invocations.
	logCallScript := `printf '%s\n' "$0 $*" >> "` + logFile + `"
`
	for _, tool := range []string{"docker", "kind", "kubectl", "helm", "jq", "openssl", "curl"} {
		stubScript := `#!/bin/bash
` + logCallScript + `
exit 0
`
		if err := os.WriteFile(filepath.Join(tempDir, tool), []byte(stubScript), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// System utilities needed.
	for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm", "mkdir", "chmod", "printf", "date", "seq", "sleep", "kill", "wait"} {
		realPath, err := exec.LookPath(util)
		if err == nil {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	testCases := []string{
		"--unknown",
		"--invalid-flag",
		"foo",
		"-x",
	}

	for _, arg := range testCases {
		t.Run("arg_"+arg, func(t *testing.T) {
			_ = os.WriteFile(logFile, nil, 0644)

			cmd := exec.Command(bashPath, scriptPath, arg)
			cmd.Env = []string{
				"PATH=" + tempDir + ":" + os.Getenv("PATH"),
				"TMPDIR=" + tempDir,
				"HOME=" + tempDir,
			}
			out, err := cmd.CombinedOutput()

			// Must fail.
			if err == nil {
				t.Errorf("script should fail with unknown arg %q, but succeeded", arg)
			}

			// Must mention the unknown argument.
			if !strings.Contains(string(out), "unknown") {
				t.Errorf("error should mention 'unknown'; got:\n%s", out)
			}

			// No provisioning commands should have run.
			logData, _ := os.ReadFile(logFile)
			if len(logData) > 0 {
				// The only allowed call is to check_tools (which uses 'command -v').
				// But if any tool was actually invoked beyond that, fail.
				lines := strings.Split(strings.TrimSpace(string(logData)), "\n")
				for _, line := range lines {
					// kind create, docker build, helm install, etc. should NOT appear.
					if strings.Contains(line, "create") ||
						strings.Contains(line, "build") ||
						strings.Contains(line, "install") ||
						strings.Contains(line, "apply") {
						t.Errorf("provisioning command ran before argument check: %s", line)
					}
				}
			}
		})
	}
}

// TestQuickstartTooManyArgs verifies that multiple args (e.g., --delete --unknown) fail.
func TestQuickstartTooManyArgs(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	testCases := []struct {
		name string
		args []string
	}{
		{"delete plus unknown", []string{"--delete", "--unknown"}},
		{"two valid", []string{"--delete", "--help"}},
		{"three args", []string{"a", "b", "c"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bashPath, append([]string{scriptPath}, tc.args...)...)
			out, err := cmd.CombinedOutput()

			if err == nil {
				t.Errorf("script should fail with args %v, but succeeded", tc.args)
			}

			// Must mention "too many arguments".
			if !strings.Contains(string(out), "too many") {
				t.Errorf("error should mention 'too many'; got:\n%s", out)
			}
		})
	}
}

// TestQuickstartHelp verifies that -h and --help work.
func TestQuickstartHelp(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "quickstart.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	for _, flag := range []string{"-h", "--help"} {
		t.Run(flag, func(t *testing.T) {
			cmd := exec.Command(bashPath, scriptPath, flag)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("script should succeed with %s: %v\n%s", flag, err, out)
			}
			if !strings.Contains(string(out), "Usage:") {
				t.Errorf("help output should contain 'Usage:'; got:\n%s", out)
			}
		})
	}
}
