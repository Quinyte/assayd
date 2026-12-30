// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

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

// TestCrdHasFieldHelpers tests the crd_has_field function from upgrade-test.sh
// by sourcing the script and calling the function directly with stubbed kubectl.
func TestCrdHasFieldHelpers(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "upgrade-test.sh")
	tempDir := t.TempDir()

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	// Create stub kubectl that logs calls and returns configured responses.
	// The state file controls what kubectl returns.
	stateFile := filepath.Join(tempDir, "kubectl-state.txt")
	logFile := filepath.Join(tempDir, "kubectl.log")

	// kubectlState: "success:<stdout>", "error:<stderr>", or "notfound"
	writeKubectl := func(state string) {
		_ = os.WriteFile(stateFile, []byte(state), 0644)
		stubScript := `#!/bin/bash
echo "$*" >> "` + logFile + `"
state=$(cat "` + stateFile + `")
case "$state" in
  success:*)
    echo "${state#success:}"
    exit 0
    ;;
  error:*)
    echo "${state#error:}" >&2
    exit 1
    ;;
  notfound)
    echo "Error from server (NotFound): crds.apiextensions.k8s.io \"$3\" not found" >&2
    exit 1
    ;;
  warning:*)
    # Empty stdout, warning on stderr - must NOT count as field-present
    echo "${state#warning:}" >&2
    exit 0
    ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(tempDir, "kubectl"), []byte(stubScript), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Link system utilities
	for _, util := range []string{"grep", "cat", "sed", "awk", "mktemp", "rm"} {
		realPath, _ := exec.LookPath(util)
		if realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	// Helper to run crd_has_field via bash sourcing the script.
	runCrdHasField := func(crd, fieldPath string) (bool, string) {
		_ = os.WriteFile(logFile, nil, 0644)
		// Source the script and call crd_has_field.
		// Set ACTIVE_KUBECONFIG to avoid unbound variable error.
		cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
export ACTIVE_KUBECONFIG="/fake/kubeconfig"
source "`+scriptPath+`"
if crd_has_field "`+crd+`" "`+fieldPath+`"; then
  echo "PRESENT"
else
  echo "ABSENT"
fi
`)
		cmd.Env = []string{
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
			"HOME=" + tempDir,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return false, string(out)
		}
		return strings.Contains(string(out), "PRESENT"), string(out)
	}

	// Test: stdout has content = field present.
	t.Run("field present", func(t *testing.T) {
		writeKubectl("success:{\"type\":\"string\"}")
		present, out := runCrdHasField("agents.assayd.dev", "status.eval.passed")
		if !present {
			t.Errorf("expected field present; got:\n%s", out)
		}
	})

	// Test: stdout empty = field absent.
	t.Run("field absent", func(t *testing.T) {
		writeKubectl("success:")
		present, out := runCrdHasField("agents.assayd.dev", "status.nonexistent")
		if present {
			t.Errorf("expected field absent; got:\n%s", out)
		}
	})

	// Test: empty stdout + stderr warning must NOT count as present.
	// Mutation check: reading stderr instead of stdout would KILL this test.
	t.Run("warning on stderr ignored", func(t *testing.T) {
		writeKubectl("warning:Warning: some deprecation notice")
		present, out := runCrdHasField("agents.assayd.dev", "status.eval")
		if present {
			t.Errorf("stderr warning must NOT count as field present; got:\n%s", out)
		}
	})

	// Test: NotFound on CRD = error (not "field absent").
	// Mutation check: treating NotFound as "absent" would KILL this test.
	t.Run("notfound is error", func(t *testing.T) {
		writeKubectl("notfound")
		_, out := runCrdHasField("nonexistent.assayd.dev", "spec.foo")
		// Should fail with die() - look for "API error" message.
		if !strings.Contains(out, "API error") && !strings.Contains(out, "NotFound") {
			t.Errorf("NotFound should cause error, not 'absent'; got:\n%s", out)
		}
	})

	// Test: other API error = error.
	t.Run("api error fails", func(t *testing.T) {
		writeKubectl("error:Error from server (Forbidden): access denied")
		_, out := runCrdHasField("agents.assayd.dev", "spec.foo")
		if !strings.Contains(out, "API error") && !strings.Contains(out, "Forbidden") {
			t.Errorf("API error should cause failure; got:\n%s", out)
		}
	})
}

// TestKEEP1SurvivorReporting tests KEEP=1 output with various cluster states.
func TestKEEP1SurvivorReporting(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "upgrade-test.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	// Test the cleanup function's KEEP=1 branch by sourcing and calling directly.
	// Run once with the kubeconfig absent (a claim made before kind wrote it)
	// and once with it present: the cluster is reported either way, and the
	// kubeconfig only when it exists. The absent case also catches a reporting
	// line that fails under set -e and exits before reporting anything.
	for _, kubeconfigExists := range []bool{false, true} {
		t.Run(fmt.Sprintf("only created clusters reported, kubeconfig exists=%t", kubeconfigExists), func(t *testing.T) {
			tempDir := t.TempDir()
			if kubeconfigExists {
				if err := os.WriteFile(filepath.Join(tempDir, "kc1"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// Link system utilities
			for _, util := range []string{"grep", "cat", "sed", "awk", "mktemp", "rm", "shasum", "printf"} {
				realPath, _ := exec.LookPath(util)
				if realPath != "" {
					_ = os.Symlink(realPath, filepath.Join(tempDir, util))
				}
			}

			// Source the script and test the cleanup logic.
			// Since init is now inside main(), sourcing won't clobber variables.
			cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
# Set up minimal state for cleanup function
export KEEP=1
export ACTIVE_KUBECONFIG="/fake"
export CALLER_KUBECONFIG_HASH=""
export CALLER_KUBECONFIG="`+tempDir+`/.kube/config"

# Source the script to get the cleanup function (no init runs)
source "`+scriptPath+`"

# Set test-specific variables
TMPDIR_RUN="`+tempDir+`"
CLUSTER_1="test-cluster-1"
CLUSTER_2="test-cluster-2"
CLUSTER_3="test-cluster-3"
KUBECONFIG_1="`+tempDir+`/kc1"
KUBECONFIG_2="`+tempDir+`/kc2"
KUBECONFIG_3="`+tempDir+`/kc3"

# Simulate: only cluster 1 was created, not deleted
CLUSTER_1_CREATED=true
CLUSTER_2_CREATED=false
CLUSTER_3_CREATED=false
CLUSTER_1_DELETED=false
CLUSTER_2_DELETED=false
CLUSTER_3_DELETED=false
FAILED_DELETES=""

# Call cleanup directly (it will return due to KEEP=1)
cleanup
`)
			cmd.Env = []string{
				"PATH=" + tempDir + ":" + os.Getenv("PATH"),
				"HOME=" + tempDir,
			}
			out, err := cmd.CombinedOutput()
			// cleanup calls exit, so this may "fail" but we check output
			_ = err

			output := string(out)
			// Should report cluster 1
			if !strings.Contains(output, "CLUSTER_1=test-cluster-1") {
				t.Errorf("should report cluster 1; got:\n%s", output)
			}
			// Should NOT report clusters 2 or 3 (never created)
			if strings.Contains(output, "CLUSTER_2=") {
				t.Errorf("should not report cluster 2 (never created); got:\n%s", output)
			}
			if strings.Contains(output, "CLUSTER_3=") {
				t.Errorf("should not report cluster 3 (never created); got:\n%s", output)
			}
			if got := strings.Contains(output, "KUBECONFIG_1="); got != kubeconfigExists {
				t.Errorf("KUBECONFIG_1 reported=%t, want %t (the file exists=%t); got:\n%s", got, kubeconfigExists, kubeconfigExists, output)
			}
			if !strings.Contains(output, "State dir: ") {
				t.Errorf("cleanup exited before reporting the state dir; got:\n%s", output)
			}
		})
	}

	t.Run("failed deletes warned", func(t *testing.T) {
		tempDir := t.TempDir()

		// Link system utilities
		for _, util := range []string{"grep", "cat", "sed", "awk", "mktemp", "rm", "shasum", "printf"} {
			realPath, _ := exec.LookPath(util)
			if realPath != "" {
				_ = os.Symlink(realPath, filepath.Join(tempDir, util))
			}
		}

		cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
export KEEP=1
export ACTIVE_KUBECONFIG="/fake"
export CALLER_KUBECONFIG_HASH=""
export CALLER_KUBECONFIG="`+tempDir+`/.kube/config"

source "`+scriptPath+`"

# Override after source
TMPDIR_RUN="`+tempDir+`"
CLUSTER_1="test-cluster-1"
CLUSTER_2="test-cluster-2"
CLUSTER_3="test-cluster-3"
KUBECONFIG_1="`+tempDir+`/kc1"
KUBECONFIG_2="`+tempDir+`/kc2"
KUBECONFIG_3="`+tempDir+`/kc3"

# Simulate: cluster 1 created, delete failed
CLUSTER_1_CREATED=true
CLUSTER_2_CREATED=true
CLUSTER_3_CREATED=false
CLUSTER_1_DELETED=false  # delete failed
CLUSTER_2_DELETED=true   # delete succeeded
CLUSTER_3_DELETED=false
FAILED_DELETES="      test-cluster-1\n"

cleanup
`)
		cmd.Env = []string{
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
			"HOME=" + tempDir,
		}
		out, _ := cmd.CombinedOutput()
		output := string(out)

		// Should warn about failed delete
		if !strings.Contains(output, "failed") || !strings.Contains(output, "test-cluster-1") {
			t.Errorf("should warn about failed delete; got:\n%s", output)
		}
		// Cluster 1 survives (created, not deleted)
		if !strings.Contains(output, "CLUSTER_1=test-cluster-1") {
			t.Errorf("should report cluster 1 as survivor; got:\n%s", output)
		}
		// Cluster 2 should NOT be reported (deleted successfully)
		if strings.Contains(output, "CLUSTER_2=") {
			t.Errorf("should not report cluster 2 (deleted); got:\n%s", output)
		}
	})
}

// TestAssertUngatedAgent verifies the assert_ungated_agent function in TEST 4.
// Uses the REAL function from the script, not duplicated logic.
func TestAssertUngatedAgent(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "upgrade-test.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()

	// Create stub kubectl that returns conditions.
	writeKubectl := func(gsStatus, gsReason string) {
		stubScript := `#!/bin/bash
# get_condition extracts conditions via jsonpath
if [[ "$*" == *"GatesSkipped"*"status"* ]]; then
  echo "` + gsStatus + `"
  exit 0
fi
if [[ "$*" == *"GatesSkipped"*"reason"* ]]; then
  echo "` + gsReason + `"
  exit 0
fi
exit 0
`
		_ = os.WriteFile(filepath.Join(tempDir, "kubectl"), []byte(stubScript), 0755)
	}

	// Link system utilities
	for _, util := range []string{"grep", "cat", "sed", "awk", "mktemp", "rm", "seq"} {
		realPath, _ := exec.LookPath(util)
		if realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	t.Run("absent GatesSkipped fails", func(t *testing.T) {
		// Return empty status and reason (condition absent)
		writeKubectl("", "")

		// Use the REAL assert_ungated_agent function from the script.
		cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
export ACTIVE_KUBECONFIG="/fake"
source "`+scriptPath+`"

if assert_ungated_agent "test-smoke"; then
  echo "PASS (unexpected)"
  exit 0
else
  echo "FAIL (expected): $(assert_ungated_agent "test-smoke" 2>&1)"
  exit 1
fi
`)
		cmd.Env = []string{
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
			"HOME=" + tempDir,
		}
		out, err := cmd.CombinedOutput()

		// Should fail because GatesSkipped is absent
		if err == nil {
			t.Errorf("should fail when GatesSkipped is absent; got:\n%s", out)
		}
		if !strings.Contains(string(out), "FAIL") {
			t.Errorf("should report failure; got:\n%s", out)
		}
	})

	t.Run("wrong reason fails", func(t *testing.T) {
		// Return True but wrong reason
		writeKubectl("True", "WrongReason")

		cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
export ACTIVE_KUBECONFIG="/fake"
source "`+scriptPath+`"

if assert_ungated_agent "test-smoke"; then
  echo "PASS (unexpected)"
  exit 0
else
  echo "FAIL (expected)"
  exit 1
fi
`)
		cmd.Env = []string{
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
			"HOME=" + tempDir,
		}
		out, err := cmd.CombinedOutput()

		if err == nil {
			t.Errorf("should fail when reason is wrong; got:\n%s", out)
		}
	})

	t.Run("correct condition passes", func(t *testing.T) {
		// Return correct condition
		writeKubectl("True", "NoGatesDeclared")

		cmd := exec.Command(bashPath, "-c", `
set -euo pipefail
export ACTIVE_KUBECONFIG="/fake"
source "`+scriptPath+`"

if assert_ungated_agent "test-smoke"; then
  echo "PASS"
else
  echo "FAIL"
  exit 1
fi
`)
		cmd.Env = []string{
			"PATH=" + tempDir + ":" + os.Getenv("PATH"),
			"HOME=" + tempDir,
		}
		out, err := cmd.CombinedOutput()

		if err != nil {
			t.Errorf("should pass with correct condition; got:\n%s", out)
		}
		if !strings.Contains(string(out), "PASS") {
			t.Errorf("should output PASS; got:\n%s", out)
		}
	})
}

// TestSourceOnlyDoesNotExecute verifies that sourcing upgrade-test.sh does not
// execute main() or modify caller state. This kills M23 (init and traps moved
// back to source time), plus errexit, pipefail, and INT trap mutations.
// Snapshots are written to files (not command substitutions) to preserve errexit state.
func TestSourceOnlyDoesNotExecute(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "upgrade-test.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()

	// Use stub-only PATH - symlink only the utilities we need
	for _, util := range []string{"grep", "cat", "sed", "awk", "mktemp", "rm", "seq", "shasum", "date", "sort", "basename", "dirname", "tr", "diff"} {
		realPath, _ := exec.LookPath(util)
		if realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	// Files for snapshots (avoid subshells that clear errexit)
	optsBefore := filepath.Join(tempDir, "opts-before")
	optsAfter := filepath.Join(tempDir, "opts-after")
	dashBefore := filepath.Join(tempDir, "dash-before")
	dashAfter := filepath.Join(tempDir, "dash-after")
	trapsBefore := filepath.Join(tempDir, "traps-before")
	trapsAfter := filepath.Join(tempDir, "traps-after")

	// Start from a NON-strict shell and record state to files before/after sourcing.
	// Using files instead of $(…) avoids the subshell that clears errexit.
	cmd := exec.Command(bashPath, "-c", `
# Start NON-strict: no errexit, no nounset, no pipefail
set +euo pipefail 2>/dev/null || true

# Set sentinel variables that init_config would overwrite
export CALLER_KUBECONFIG="/sentinel/kubeconfig"
export TMPDIR_RUN="/sentinel/tmpdir"
export RUN_ID="sentinel-run-id"

# Snapshot $- (errexit, nounset, etc.) to a file
echo "$-" > "`+dashBefore+`"

# Snapshot set -o to a file
set -o > "`+optsBefore+`"

# Set custom traps for EXIT, INT, TERM, HUP
trap 'echo EXIT_TRAP_FIRED' EXIT
trap 'echo INT_TRAP_FIRED' INT
trap 'echo TERM_TRAP_FIRED' TERM
trap 'echo HUP_TRAP_FIRED' HUP

# Snapshot trap state to a file
trap -p EXIT > "`+trapsBefore+`"
trap -p INT >> "`+trapsBefore+`"
trap -p TERM >> "`+trapsBefore+`"
trap -p HUP >> "`+trapsBefore+`"

# Source the script (should only define functions, not execute anything)
source "`+scriptPath+`"

# Snapshot state after sourcing
echo "$-" > "`+dashAfter+`"
set -o > "`+optsAfter+`"
trap -p EXIT > "`+trapsAfter+`"
trap -p INT >> "`+trapsAfter+`"
trap -p TERM >> "`+trapsAfter+`"
trap -p HUP >> "`+trapsAfter+`"

# Compare $- (errexit is 'e') - trim whitespace for comparison
dash_b=$(cat "`+dashBefore+`" | tr -d '\n')
dash_a=$(cat "`+dashAfter+`" | tr -d '\n')
if [[ "$dash_b" != "$dash_a" ]]; then
  echo "FAIL: \$- changed from [$dash_b] to [$dash_a]"
  exit 1
fi

# Compare set -o (sort to handle order differences)
if ! diff <(sort "`+optsBefore+`") <(sort "`+optsAfter+`") >/dev/null 2>&1; then
  echo "FAIL: set -o changed"
  diff "`+optsBefore+`" "`+optsAfter+`"
  exit 1
fi

# Compare traps (sort to handle order)
if ! diff <(sort "`+trapsBefore+`") <(sort "`+trapsAfter+`") >/dev/null 2>&1; then
  echo "FAIL: traps changed"
  echo "before:"
  cat "`+trapsBefore+`"
  echo "after:"
  cat "`+trapsAfter+`"
  exit 1
fi

# Verify sentinel variables unchanged
if [ "${CALLER_KUBECONFIG}" != "/sentinel/kubeconfig" ]; then
  echo "FAIL: CALLER_KUBECONFIG changed to ${CALLER_KUBECONFIG}"
  exit 1
fi
if [ "${TMPDIR_RUN}" != "/sentinel/tmpdir" ]; then
  echo "FAIL: TMPDIR_RUN changed to ${TMPDIR_RUN}"
  exit 1
fi
if [ "${RUN_ID}" != "sentinel-run-id" ]; then
  echo "FAIL: RUN_ID changed to ${RUN_ID}"
  exit 1
fi

# Verify no state dir was created
if compgen -G "${TMPDIR:-/tmp}/assayd-upgrade-*" >/dev/null 2>&1; then
  echo "FAIL: state dir was created during source"
  exit 1
fi

echo "PASS: sourcing did not execute main or modify caller state"
`)
	cmd.Env = []string{
		"PATH=" + tempDir,
		"HOME=" + tempDir,
		"TMPDIR=" + tempDir,
	}
	out, err := cmd.CombinedOutput()

	if err != nil {
		t.Errorf("source-only test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Errorf("expected PASS; got:\n%s", out)
	}
}

// TestClusterCreatedTiming verifies CLUSTER_N_CREATED is set inside create_kind_cluster
// BEFORE kubectl cluster-info is called. We test this by:
// 1. Stubbing kind create to succeed
// 2. Stubbing kubectl cluster-info to fail
// 3. Running with KEEP=1
// 4. Verifying cleanup reports the cluster as "kept" (which requires CLUSTER_1_CREATED=true)
// A flag set to false must FAIL because cleanup wouldn't report it as kept.
func TestClusterCreatedTiming(t *testing.T) {
	root := repoRoot(t)
	scriptPath := filepath.Join(root, "hack", "upgrade-test.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()

	// Track cluster name for cleanup verification
	clusterFile := filepath.Join(tempDir, "cluster-name")

	// Create stub script that handles kind, kubectl, helm, docker, jq
	stubScript := fmt.Sprintf(`#!/bin/bash
tool=$(basename "$0")
case "$tool" in
  kind)
    if [[ "$1" == "create" ]]; then
      # Save cluster name for verification
      for ((i=1; i<=$#; i++)); do
        if [[ "${!i}" == "--name" ]]; then
          j=$((i+1))
          echo "${!j}" > %q
        fi
        if [[ "${!i}" == "--kubeconfig" ]]; then
          j=$((i+1))
          mkdir -p "$(dirname "${!j}")"
          echo "apiVersion: v1" > "${!j}"
          chmod 600 "${!j}"
        fi
      done
      exit 0
    fi
    if [[ "$1" == "delete" ]]; then exit 0; fi
    if [[ "$1" == "get" ]]; then echo ""; exit 0; fi
    ;;
  kubectl)
    if [[ "$*" == *"cluster-info"* ]]; then
      # Fail cluster-info to simulate cluster not ready
      exit 1
    fi
    exit 0
    ;;
  helm)
    if [[ "$1" == "show" ]]; then exit 0; fi
    exit 0
    ;;
  docker)
    if [[ "$1" == "build" ]]; then exit 0; fi
    exit 0
    ;;
  jq)
    exit 0
    ;;
esac
exit 0
`, clusterFile)
	stubPath := filepath.Join(tempDir, "stub")
	if err := os.WriteFile(stubPath, []byte(stubScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Symlink tools to stub
	for _, tool := range []string{"kind", "kubectl", "helm", "docker", "jq"} {
		_ = os.Symlink(stubPath, filepath.Join(tempDir, tool))
	}

	// Symlink real utilities
	for _, util := range []string{"grep", "cat", "sed", "awk", "head", "tail", "sort", "rm",
		"mkdir", "chmod", "printf", "date", "seq", "sleep", "mktemp", "basename",
		"dirname", "touch", "shasum", "tr", "wc"} {
		realPath, _ := exec.LookPath(util)
		if realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	// Run the full script. It will fail when cluster-info fails (die exits),
	// but with KEEP=1, cleanup should report the cluster as kept.
	// This requires CLUSTER_1_CREATED to be set to true BEFORE cluster-info.
	cmd := exec.Command(bashPath, scriptPath)
	cmd.Dir = tempDir
	cmd.Env = []string{
		"PATH=" + tempDir,
		"HOME=" + tempDir,
		"TMPDIR=" + tempDir,
		"KEEP=1",
	}
	out, runErr := cmd.CombinedOutput()

	// Script should have failed (cluster-info fails)
	if runErr == nil {
		t.Error("script should fail when cluster-info fails")
	}

	// Verify cluster was created (kind create was called)
	clusterName, err := os.ReadFile(clusterFile)
	if err != nil {
		t.Fatalf("cluster name not saved: kind create not called? output:\n%s", out)
	}

	// With KEEP=1 and CLUSTER_1_CREATED=true, cleanup should report the cluster as kept.
	// Look for the KEEP=1 claimed-clusters message AND the cluster name.
	if !strings.Contains(string(out), "clusters this run claimed and may have created") {
		t.Errorf("expected 'clusters this run claimed and may have created' in output (requires CLUSTER_1_CREATED=true before cluster-info); cluster=%s, output:\n%s", strings.TrimSpace(string(clusterName)), out)
	}

	// Also verify the specific cluster is listed
	if !strings.Contains(string(out), "CLUSTER_1="+strings.TrimSpace(string(clusterName))) {
		t.Errorf("expected cluster name in KEEP=1 output; got:\n%s", out)
	}
}

func TestUpgradeCleanupOwnsKindBeforeCreate(t *testing.T) {
	for _, tt := range []struct {
		name, create, want string
		code               int
	}{
		{"TERM during create", "create_kind_cluster", "delete cluster --name test-kind", 143},
		{"TERM during pinned create", "create_kind_cluster_with_image", "delete cluster --name test-kind", 143},
		{"failed delete", "", "retry: kind delete cluster --name test-kind", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := `#!/bin/bash
case "$1" in
  create) echo private-kubeconfig > "$KUBECONFIG_1"; kill -TERM "$PPID" ;;
  delete) echo "$*" >> "$KIND_TRACE"
          if [[ "$FAIL_DELETE" = yes ]]; then echo 'kind delete failed in stub' >&2; exit 9; fi ;;
  *) exit 99 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "kind"), []byte(stub), 0755); err != nil {
				t.Fatal(err)
			}
			trace := filepath.Join(dir, "trace")
			state := filepath.Join(dir, "state")
			kc := filepath.Join(state, "private-config")
			cmd := exec.Command("bash", "-s", "--", filepath.Join(repoRoot(t), "hack", "upgrade-test.sh"), tt.create, state, kc)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "KIND_TRACE="+trace)
			cmd.Stdin = strings.NewReader(`
set -euo pipefail
source "$1"
export KEEP=0 FAIL_DELETE=no KUBECONFIG_1="$4"
CLUSTER_1=test-kind
CLUSTER_1_CREATED=false
CLUSTER_1_DELETED=false
TMPDIR_RUN="$3"
CALLER_KUBECONFIG="$3/never-created"
CALLER_KUBECONFIG_HASH=""
mkdir -p "$TMPDIR_RUN"
trap cleanup EXIT
trap 'exit 143' TERM
if [[ -n "$2" ]]; then
  "$2" "$CLUSTER_1" "$KUBECONFIG_1" CLUSTER_1_CREATED
else
  CLUSTER_1_CREATED=true
  FAIL_DELETE=yes
  echo private-kubeconfig > "$KUBECONFIG_1"
fi
`)
			out, err := cmd.CombinedOutput()
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != tt.code {
				t.Fatalf("wanted exit %d, got %v\n%s", tt.code, err, out)
			}
			calls, err := os.ReadFile(trace)
			if err != nil || string(calls) != "delete cluster --name test-kind --kubeconfig "+kc+"\n" {
				t.Fatalf("wrong delete attempt: %q, %v\n%s", calls, err, out)
			}
			if tt.create == "" {
				if !strings.Contains(string(out), tt.want) || !strings.Contains(string(out), kc) || !strings.Contains(string(out), "kind delete failed in stub") {
					t.Fatalf("missing failure and retry details:\n%s", out)
				}
				if data, err := os.ReadFile(kc); err != nil || string(data) != "private-kubeconfig\n" {
					t.Fatalf("private kubeconfig not preserved: %q, %v", data, err)
				}
			} else if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("deleted cluster left its state dir behind: %v", err)
			}
		})
	}
}

// TestUpgrade080Assertions drives the checks TEST 6 calls immediately before
// and after Helm. The live kind test supplies these observations from the API;
// the stub keeps deliberate wrong-expectation runs out of the cluster.
func TestUpgrade080Assertions(t *testing.T) {
	for _, tt := range []struct {
		name, call, toolStatus, anonymousStatus, want string
		fail                                          bool
		// setup runs after the defaults, so a case can break one observation.
		setup string
	}{
		{"before", "assert_080_before_upgrade", "True", "401", "PASS: ToolPolicyApplied=True before upgrade", false, ""},
		{"after", "assert_080_after_upgrade", "True", "401", "PASS: activeRevisionDigest unchanged after upgrade: baseline-digest", false, ""},
		{"tool policy failure prints diagnostics", "assert_080_before_upgrade", "Unknown", "401", "status=Unknown, reason=PolicyReason, message=the full condition message", true, ""},
		{"anonymous success is refused", "assert_080_before_upgrade", "True", "200", "Anonymous HTTP 200 body: anonymous-body", true, ""},
		// Each post-upgrade check, broken alone, fails the post-upgrade
		// assertion: removing any one of them from assert_080_after_upgrade
		// turns its row green, and so fails this test.
		{"after: anonymous success is refused", "assert_080_after_upgrade", "True", "200", "Gateway probe after upgrade", true, ""},
		{"after: tool policy not True", "assert_080_after_upgrade", "Unknown", "401", "ToolPolicyApplied did not reach True after upgrade", true, ""},
		{"after: digest changed", "assert_080_after_upgrade", "True", "401", "activeRevisionDigest changed after upgrade", true, "PRE_UPGRADE_DIGEST=other-digest"},
		{"after: old operator image", "assert_080_after_upgrade", "True", "401", "HEAD operator image not running after upgrade", true, "IMAGE=assayd-operator:other"},
		{"before: the tool does not answer", "assert_080_before_upgrade", "True", "401", "the tool before upgrade: expected served", true, "TOOL_BODY=404"},
		{"after: the tool does not answer", "assert_080_after_upgrade", "True", "401", "the tool after upgrade: expected served", true, "TOOL_BODY=404"},
		{"after: the Agent's Pod was replaced", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "POD_UID=other"},
		{"after: the Agent's Deployment was written", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "DEPLOY_GENERATION=3"},
		{"after: HEAD wrote the window and nothing else", "assert_080_after_upgrade", "True", "401", "PASS: activeRevisionDigest unchanged after upgrade: baseline-digest", false, "DEPLOY_GENERATION=3 WINDOW=10"},
		{"after: HEAD wrote the window and then something else", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "DEPLOY_GENERATION=4 WINDOW=10"},
		{"after: HEAD wrote the window and another field in one write", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "DEPLOY_GENERATION=3 WINDOW=10 REPLICAS=2"},
		{"after: HEAD wrote another window", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "DEPLOY_GENERATION=3 WINDOW=9"},
		{"after: no workload to compare", "assert_080_after_upgrade", "True", "401", "the Agent's Deployment or Pods changed after upgrade", true, "PRE_UPGRADE_WORKLOAD="},
		{"after: the tool policy changed", "assert_080_after_upgrade", "True", "401", "the Agent's tool policy changed after upgrade", true, "POLICY_ACTION=Require"},
		{"after: the tool policy was replaced", "assert_080_after_upgrade", "True", "401", "the Agent's tool policy changed after upgrade", true, "POLICY_UID=other"},
		{"after: the tool route was replaced", "assert_080_after_upgrade", "True", "401", "the Agent's tool route was replaced by the upgrade", true, "ROUTE_UID=other"},
		{"after: no tool route to compare", "assert_080_after_upgrade", "True", "401", "the Agent's tool route was replaced by the upgrade", true, "PRE_UPGRADE_ROUTE_UID="},
		{"after: the status record changed", "assert_080_after_upgrade", "True", "401", "the Agent's recorded tool publication changed after upgrade", true, "INTENT_FORMAT=other"},
		{"after: the recorded intent changed", "assert_080_after_upgrade", "True", "401", "the Agent's recorded tool publication changed after upgrade", true, "INTENT=other"},
		{"after: the recorded intent was replaced", "assert_080_after_upgrade", "True", "401", "the Agent's recorded tool publication changed after upgrade", true, "INTENT_UID=other"},
		{"after: no record to compare", "assert_080_after_upgrade", "True", "401", "the Agent's recorded tool publication changed after upgrade", true, "PRE_UPGRADE_PUBLICATION="},
		{"after: not served", "assert_080_after_upgrade", "True", "401", "did not report Ready under API keys with its gate passed after upgrade", true, "SERVED=Degraded/False/apikey/True"},
		{"after: keyed request refused", "assert_080_after_upgrade", "True", "401", "Keyed HTTP 503 body", true, "KEYED_STATUS=503"},
		{"after: keyed 200 without a completed task", "assert_080_after_upgrade", "True", "401", "Gateway probe after upgrade", true, `KEYED_BODY='{"task":{"status":{"state":"TASK_STATE_FAILED"}}}'`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-s", "--", filepath.Join(repoRoot(t), "hack", "upgrade-test.sh"), tt.call, tt.toolStatus, tt.anonymousStatus, tt.setup)
			cmd.Stdin = strings.NewReader(`
set -euo pipefail
source "$1"
export ACTIVE_KUBECONFIG=/fake/kubeconfig
IMAGE=assayd-operator:upgrade-test
PRE_UPGRADE_DIGEST=baseline-digest
PRE_UPGRADE_WORKLOAD='[["deploy-uid",2,{"replicas":1}],["pod-uid"]]'
PRE_UPGRADE_TOOL_POLICY='["policy-uid",{"action":"Allow"}]'
PRE_UPGRADE_PUBLICATION='[{"intentFormat":"v1","materialName":"intent"},"intent-uid",{"intent":"one"}]'
PRE_UPGRADE_ROUTE_UID=route-uid
GATEWAY_NS=assayd-gateway
TOOL_HOST=tools.example TOOLS_URL=http://gateway.assayd-gateway.svc.cluster.local:8081
TOOL_STATUS="$3"
ANONYMOUS_STATUS="$4"
SERVING_URL=http://gateway.assayd-gateway.svc.cluster.local:8080
API_KEY=fixture-key
SERVED='Ready/True/apikey/True'
KEYED_STATUS=200
KEYED_BODY='{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"metadata":{"agent":"upgrade-test"},"artifacts":[{"parts":[{"text":"echo: probe"}]}]}}'
OPERATOR_IMAGE=assayd-operator:upgrade-test
DEPLOY_GENERATION=2 WINDOW=null REPLICAS=1 POD_UID=pod-uid POLICY_UID=policy-uid POLICY_ACTION=Allow
ROUTE_UID=route-uid INTENT_FORMAT=v1 INTENT=one INTENT_UID=intent-uid
TOOL_BODY=$'data: echo: upgrade\n200'
[ -z "$5" ] || eval "$5"
sleep() { SECONDS=$((SECONDS + 301)); }
kubectl() {
  [[ "$1 $2" == "--kubeconfig /fake/kubeconfig" ]] || return 2
  case "$*" in
    *"get agent upgrade-test"*"status.phase"*) echo "$SERVED" ;;
    *"get agent upgrade-test"*"status.activeRevisionDigest"*) echo 'baseline-digest' ;;
    *"get agent upgrade-test"*"{.status.activeRevision}"*) echo 'rev-active' ;;
    *"get deploy -A -l assayd.dev/agent=upgrade-test,assayd.dev/revision=rev-active -o json")
      echo '{"items":[{"metadata":{"uid":"deploy-uid","generation":'"$DEPLOY_GENERATION"'},"spec":{"minReadySeconds":'"$WINDOW"',"replicas":'"$REPLICAS"'}}]}' ;;
    *"get pods -A -l assayd.dev/agent=upgrade-test,assayd.dev/revision=rev-active -o json")
      echo '{"items":[{"metadata":{"uid":"'"$POD_UID"'"}}]}' ;;
    *"get agent upgrade-test"*"status.toolPolicy.routeName"*) echo 'tools-route' ;;
    *"-n assayd-gateway get agentgatewaypolicy tools-route -o json")
      echo '{"metadata":{"uid":"'"$POLICY_UID"'"},"spec":{"action":"'"$POLICY_ACTION"'"}}' ;;
    *"get agent upgrade-test"*"{.status.toolPolicy}"*)
      echo '{"materialName":"intent","routeUID":"'"$ROUTE_UID"'","intentFormat":"'"$INTENT_FORMAT"'"}' ;;
    *"-n assayd-run-default get configmap intent -o json")
      echo '{"metadata":{"uid":"'"$INTENT_UID"'"},"data":{"intent":"'"$INTENT"'"}}' ;;
    *"-n assayd-gateway get httproute tools-route -o json") echo '{"metadata":{"uid":"'"$ROUTE_UID"'"}}' ;;
    *" -n default exec -i upgrade-probe -- curl "*"Host: tools.example"*"${TOOLS_URL}/mcp")
      [ -z "$(cat)" ] || return 2
      printf '%s' "$TOOL_BODY" ;;
    *"get agent upgrade-test"*"ToolPolicyApplied')].status"*) echo "$TOOL_STATUS" ;;
    *"get agent upgrade-test"*"ToolPolicyApplied')].reason"*) echo 'PolicyReason' ;;
    *"get agent upgrade-test"*"ToolPolicyApplied')].message"*) echo 'the full condition message' ;;
    *"get pods"*)
      echo '{"items":[{"metadata":{},"spec":{"containers":[{"name":"operator","image":"'"$OPERATOR_IMAGE"'"}]},"status":{"containerStatuses":[{"name":"operator","ready":true,"state":{"running":{}}}]}}]}' ;;
    *" -n default exec -i upgrade-probe -- curl "*"Host: upgrade-test.default.assayd.internal"*"${SERVING_URL}/message:send")
      if [ "$(cat)" = 'header = "Authorization: Bearer fixture-key"' ]; then
        printf '%s\n%s' "$KEYED_BODY" "$KEYED_STATUS"
      else
        printf '%s\n%s' 'anonymous-body' "$ANONYMOUS_STATUS"
      fi ;;
    *" logs "*) echo 'operator log sentinel' ;;
    *"get httproute,agentgatewaypolicy,agentgatewaybackend"*) echo 'gateway objects sentinel' ;;
    *) echo "unexpected kubectl call: $*" >&2; return 2 ;;
  esac
}
"$2" with
`)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tt.fail || !strings.Contains(string(out), tt.want) {
				t.Fatalf("%s: expected failure=%t and %q; got %v\n%s", tt.call, tt.fail, tt.want, err, out)
			}
			if tt.toolStatus == "Unknown" && (!strings.Contains(string(out), "operator log sentinel") || !strings.Contains(string(out), "gateway objects sentinel")) {
				t.Fatalf("missing failure diagnostics:\n%s", out)
			}
		})
	}
}

// Design 37 D8: "nothing changed" has to notice each thing that could.
// The setup is a jq filter over the cluster that the second reading sees.
func TestUpgrade090Unchanged(t *testing.T) {
	const unchanged = "revisions, Deployments, Pods, routes and policies are unchanged after"
	const changed = "Agents that use neither new field changed after"
	for _, tt := range []struct {
		name, read, change, want string
		fail                     bool
	}{
		{"nothing changed", "get_090_snapshot", ".", unchanged, false},
		{"only what a reconcile writes", "get_090_snapshot", `.agents[0].metadata.resourceVersion = "2" | .httproute[0].status = {seen: true}`, unchanged, false},
		{"a new revision", "get_090_snapshot", `.agents[0].status.activeRevision = "other"`, changed, true},
		{"a new digest", "get_090_snapshot", `.agents[1].status.activeRevisionDigest = "other"`, changed, true},
		{"an Agent was replaced", "get_090_snapshot", `.agents[0].metadata.uid = "other"`, changed, true},
		{"a Deployment was written", "get_090_snapshot", `.deploy[1].metadata.generation = 2`, changed, true},
		{"HEAD wrote the window and nothing else", "get_090_snapshot", `.deploy[] |= (.metadata.generation = 2 | .spec.minReadySeconds = 10)`, unchanged, false},
		{"HEAD wrote the window and then something else", "get_090_snapshot", `.deploy[1] |= (.metadata.generation = 3 | .spec.minReadySeconds = 10)`, changed, true},
		{"HEAD wrote the window and another field in one write", "get_090_snapshot", `.deploy[1] |= (.metadata.generation = 2 | .spec.minReadySeconds = 10 | .spec.replicas = 2)`, changed, true},
		{"a Deployment was replaced", "get_090_snapshot", `.deploy[0].metadata.uid = "other"`, changed, true},
		{"a Pod was replaced", "get_090_snapshot", `.pods[1].metadata.uid = "other"`, changed, true},
		{"a Pod was added", "get_090_snapshot", `.pods += [.pods[0] | .metadata.name = "third"]`, changed, true},
		{"a route was replaced", "get_090_snapshot", `.httproute[0].metadata.uid = "other"`, changed, true},
		{"a route was written", "get_090_snapshot", `.httproute[3].spec.host = "other"`, changed, true},
		{"a route was added", "get_090_snapshot", `.httproute += [.httproute[0] | .metadata.name = "fifth"]`, changed, true},
		{"a policy was replaced", "get_090_snapshot", `.agentgatewaypolicy[3].metadata.uid = "other"`, changed, true},
		{"a policy was written", "get_090_snapshot", `.agentgatewaypolicy[0].spec.host = "other"`, changed, true},
		{"a route was written and put back", "get_090_snapshot", `.httproute[0].metadata.generation = 3`, changed, true},
		{"a policy was written and put back", "get_090_snapshot", `.agentgatewaypolicy[1].metadata.generation = 3`, changed, true},
		{"after the repair: the tool route was replaced", "get_090_snapshot_repaired", `.httproute[2].metadata |= (.uid = "other" | .generation = 2)`, unchanged, false},
		{"after the repair: the Agent's own route was written and put back", "get_090_snapshot_repaired", `.httproute[1].metadata.generation = 3`, changed, true},
		{"after the repair: the tool route was written", "get_090_snapshot_repaired", `.httproute[2].spec.host = "other"`, changed, true},
		{"after the repair: the Agent's own route was replaced", "get_090_snapshot_repaired", `.httproute[0].metadata.uid = "other"`, changed, true},
		{"after the repair: a tool policy was replaced", "get_090_snapshot_repaired", `.agentgatewaypolicy[2].metadata.uid = "other"`, changed, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, tt.change, `
before=$(CHANGE=. "$3") || exit 9
assert_090_unchanged "after the upgrade" "$before" "$3"
`, tt.read)
			if (err != nil) != tt.fail || !strings.Contains(out, tt.want) {
				t.Fatalf("expected failure=%t and %q; got %v\n%s", tt.fail, tt.want, err, out)
			}
		})
	}

	// A reading that misses something is no baseline: it could only be compared
	// with one that misses the same.
	for name, change := range map[string]string{
		"one Agent": `.agents |= .[:1]`, "an Agent with no revision": `.agents[0].status = {}`,
		"one Deployment": `.deploy |= .[:1]`, "one Pod": `.pods |= .[:1]`,
		"three routes": `.httproute |= .[:3]`, "three policies": `.agentgatewaypolicy |= .[:3]`,
	} {
		t.Run("no baseline from "+name, func(t *testing.T) {
			if out, err := run090(t, change, `get_090_snapshot`); err == nil {
				t.Fatalf("the reading succeeded:\n%s", out)
			}
		})
	}
	if out, err := run090(t, ".", `assert_090_unchanged "after the upgrade" "" get_090_snapshot`); err == nil {
		t.Fatalf("an empty baseline was accepted:\n%s", out)
	}
}

// The v0.10 snapshot uses the same normalization as the earlier upgrade
// lanes. Give its three Agent/four revision rows to the stub API and check
// that an unrelated spec edit cannot hide inside the one window generation.
func TestUpgrade0100WindowSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		unchanged    bool
	}{
		{"window only", `.deploy[] |= (.metadata.generation = 2 | .spec.minReadySeconds = 10)`, true},
		{"window and replicas in one write", `.deploy[] |= (.metadata.generation = 2 | .spec.minReadySeconds = 10) | .deploy[0].spec.replicas = 2`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run090(t, tc.change, `
CLUSTER=$(jq '
  .agents = [
    {metadata: {name: "upgrade-serving"}, status: {activeRevision: "a", activeRevisionDigest: "ad", candidateRevision: "b", candidateRevisionDigest: "bd"}},
    {metadata: {name: "upgrade-toolless"}, status: {activeRevision: "c", activeRevisionDigest: "cd"}},
    {metadata: {name: "upgrade-waiting"}, status: {candidateRevision: "d", candidateRevisionDigest: "dd"}}
  ] |
  .deploy += [.deploy[] | .metadata.name += "-extra" | .metadata.uid += "-extra"] |
  .pods += [.pods[] | .metadata.name += "-extra" | .metadata.uid += "-extra"]
' <<< "$CLUSTER")
before=$(CHANGE=. get_0100_revisions)
after=$(get_0100_revisions)
if [ "$before" = "$after" ]; then echo unchanged; else echo changed; fi
`)
			want := "changed"
			if tc.unchanged {
				want = "unchanged"
			}
			if err != nil || strings.TrimSpace(out) != want {
				t.Fatalf("want %s, got %v: %s", want, err, out)
			}
		})
	}
}

// Design 02 A94: an upgrade gives every revision's Deployment the window. The
// first filter is the cluster of the published release, the second is HEAD's.
func TestUpgradeWindowWritten(t *testing.T) {
	const all = `.deploy[].spec.minReadySeconds = 10`
	const nothingShown, notWritten = "so the upgrade shows nothing", "HEAD did not write the 10-second window onto each of the 2 Deployments"
	for _, tt := range []struct{ name, before, after, want string }{
		{"onto each", ".", all, "PASS: HEAD wrote the 10-second window onto each of the 2 Deployments"},
		{"onto none", ".", ".", notWritten},
		{"onto one of two", ".", `.deploy[0].spec.minReadySeconds = 10`, notWritten},
		{"another length", ".", `.deploy[].spec.minReadySeconds = 9`, notWritten},
		{"one had it before", `.deploy[0].spec.minReadySeconds = 10`, all, nothingShown},
		{"no Deployment before", `.deploy = []`, all, "no reading"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, tt.after, `
UPGRADE_TEST="TEST 7"
windowed=$(CHANGE="$3" get_windowed_deployments) || { echo "no reading"; exit 1; }
assert_window_written "$windowed" 2>&1
`, tt.before)
			if (err != nil) == strings.HasPrefix(tt.want, "PASS") || !strings.Contains(out, tt.want) {
				t.Fatalf("want %q; got %v\n%s", tt.want, err, out)
			}
		})
	}
	if out, err := run090(t, all, `UPGRADE_TEST="TEST 7"; assert_window_written "" 2>&1`); err == nil {
		t.Fatalf("an empty reading before the upgrade was accepted:\n%s", out)
	}
}

// Neither new field is set, so neither status field may appear.
func TestUpgrade090CallerReports(t *testing.T) {
	for _, tt := range []struct{ name, change, want string }{
		{"no report", ".", "none"},
		{"a condition", `.agents[1].status.conditions += [{type: "AgentCallersApplied", status: "False"}]`, "present"},
		{"a status record", `.agents[0].status.agentCallers = {routeName: "r"}`, "present"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, tt.change, `get_090_caller_reports`)
			if err != nil || strings.TrimSpace(out) != tt.want {
				t.Fatalf("got %q, %v; want %q", out, err, tt.want)
			}
		})
	}
	if out, err := run090(t, `.agents |= .[:1]`, `get_090_caller_reports`); err == nil {
		t.Fatalf("one Agent was enough:\n%s", out)
	}
}

// Only a completed task of the called Agent is an answer. The stub runs the
// Pod's own script, so these rows also say which credential it sends.
func TestUpgrade090Call(t *testing.T) {
	const task = `{"task":{"status":{"state":"%s"},"metadata":{"agent":"%s","authorization":"false"},"artifacts":[{"parts":[{"text":"%s"}]}]}}` + "\n%s"
	answer := fmt.Sprintf(task, "TASK_STATE_COMPLETED", "upgrade-called", "echo: call", "200")
	const incomplete = "200 without the called Agent's answer"
	for _, tt := range []struct{ name, credential, setup, response, want string }{
		{"its own token", "own", "", answer, "sent own-token to called.host\nanswered"},
		{"its own token, passed on", "own", "", strings.Replace(answer, "false", "true", 1), "sent own-token to called.host\nanswered, and was sent the token"},
		{"an Agent that does not say", "own", "", strings.Replace(answer, "authorization", "other", 1), "sent own-token to called.host\n" + incomplete},
		{"its tool token", "tool", "", "x\n401", "sent tool-token to called.host\n401"},
		{"a minted token", "stdin", "", "x\n401", "sent minted-token to called.host\n401"},
		{"no token", "none", "", "x\n401", "sent nothing to called.host\n401"},
		{"an empty tool token is no evidence", "tool", `: > "$PODFS/tool"`, "x\n401", "transport-error"},
		{"an empty token of its own is no evidence", "own", `: > "$PODFS/agents/called.host"`, "x\n401", "transport-error"},
		{"no token file", "own", `rm "$PODFS/agents/called.host"`, answer, "transport-error"},
		{"no token file for a call without a token", "none", `rm "$PODFS/agents/called.host"`, "x\n401", "transport-error"},
		{"two token files", "own", `echo x > "$PODFS/agents/other.host"`, answer, "transport-error"},
		{"no connection", "own", "", "", "sent own-token to called.host\ntransport-error"},
		{"a failed task", "own", "", fmt.Sprintf(task, "TASK_STATE_FAILED", "upgrade-called", "echo: call", "200"), "sent own-token to called.host\n" + incomplete},
		{"another Agent's answer", "own", "", fmt.Sprintf(task, "TASK_STATE_COMPLETED", "upgrade-caller", "echo: call", "200"), "sent own-token to called.host\n" + incomplete},
		{"another answer", "own", "", fmt.Sprintf(task, "TASK_STATE_COMPLETED", "upgrade-called", "other", "200"), "sent own-token to called.host\n" + incomplete},
		{"an answer with another status", "own", "", fmt.Sprintf(task, "TASK_STATE_COMPLETED", "upgrade-called", "echo: call", "503"), "sent own-token to called.host\n503"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, ".", `RESPONSE="$3"; eval "$5"; probe_090_call "$4" <<< minted-token 2>/dev/null > "$PODFS/out"; cat "$PODFS/sent" "$PODFS/out"`,
				tt.response, tt.credential, tt.setup)
			if err != nil || strings.TrimSpace(out) != tt.want {
				t.Fatalf("got %q, %v; want %q", out, err, tt.want)
			}
		})
	}
}

// A 401 counts only if it is the first answer, and a token minted for the call
// is the one that is sent. The 403 for an unlisted Agent may take a while, but
// not after an answer.
func TestUpgrade090CallNow(t *testing.T) {
	const (
		minted   = `assert_090_minted_call "its token" 401 other.host 2>&1; cat "$PODFS/sent"`
		unlisted = `assert_090_call "its token" 403 own 2>&1`
		listed   = `assert_090_call "its token" answered own 2>&1`
		answer   = `{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"metadata":{"agent":"upgrade-called","authorization":"false"},"artifacts":[{"parts":[{"text":"echo: call"}]}]}}` + "\n200"
	)
	passedOn := strings.Replace(answer, "false", "true", 1)
	for _, tt := range []struct {
		name, call, first, next, want string
		fail                          bool
	}{
		{"refused", minted, "x\n401", "x\n401", "PASS: its token: 401\nsent minted-for-other.host to called.host", false},
		{"admitted", minted, "x\n200", "x\n200", "TEST 7 FAIL: its token: expected 401", true},
		{"admitted, then refused", minted, "x\n200", "x\n401", "TEST 7 FAIL: its token: expected 401", true},
		{"unlisted: no route, then refused", unlisted, "x\n404", "x\n403", "PASS: its token: 403", false},
		{"unlisted: answered, then refused", unlisted, answer, "x\n403", "expected 403 at the called Agent's address for Agents, got answered", true},
		{"unlisted: never a route", unlisted, "x\n404", "x\n404", "got 404", true},
		{"listed: refused, then answered", listed, "x\n403", answer, "PASS: its token: answered", false},
		{"listed: the token is passed on, then not", listed, passedOn, answer, "got answered, and was sent the token", true},
		{"listed: never answered", listed, "x\n403", "x\n403", "got 403", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, ".", `RESPONSE="$3"; NEXT="$4"; `+tt.call, tt.first, tt.next)
			if (err != nil) != tt.fail || !strings.Contains(out, tt.want) || strings.Count(out, "PASS") > 1 {
				t.Fatalf("expected failure=%t and %q; got %v\n%s", tt.fail, tt.want, err, out)
			}
		})
	}
}

// The called Agent has to report a credential that it is sent, and none from
// the caller's own Pod.
func TestUpgrade090TokenStays(t *testing.T) {
	direct := func(sent string) string { return `{"task":{"metadata":{"authorization":"` + sent + `"}}}` }
	relayed := func(agent, sent string) string {
		inner, err := json.Marshal(`{"task":{"metadata":{"agent":"` + agent + `","authorization":"` + sent + `"}}}`)
		if err != nil {
			t.Fatal(err)
		}
		return `{"task":{"artifacts":[{"parts":[{"text":` + string(inner) + `}]}]}}`
	}
	const blind, sent, kept = "its report proves nothing", "want an answer of upgrade-called that saw no token", "was sent no token"
	for _, tt := range []struct{ name, direct, relayed, want string }{
		{"kept from the called Agent", direct("true"), relayed("upgrade-called", "false"), kept},
		{"passed on", direct("true"), relayed("upgrade-called", "true"), sent},
		{"an Agent that reports nothing", direct("false"), relayed("upgrade-called", "false"), blind},
		{"another Agent's answer", direct("true"), relayed("upgrade-caller", "false"), sent},
		{"the call failed", direct("true"), `{"task":{"status":{"state":"TASK_STATE_FAILED"}}}`, sent},
		{"no answer", direct("true"), "", sent},
		{"no Pod to ask", "", relayed("upgrade-called", "false"), blind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, ".", `export DIRECT="$3" RELAYED="$4"; assert_090_token_stays 2>&1`, tt.direct, tt.relayed)
			if (err == nil) != (tt.want == kept) || !strings.Contains(out, tt.want) {
				t.Fatalf("want %q; got %v\n%s", tt.want, err, out)
			}
		})
	}
}

// The older operator has to leave the route and the policy as they were.
func TestUpgrade090OperatorBack(t *testing.T) {
	const objects = `{"items":[{"kind":"HTTPRoute","metadata":{"uid":"a","generation":3}},{"kind":"AgentgatewayPolicy","metadata":{"uid":"b","generation":2}}]}`
	const changed = "changed the route or policy for other Agents"
	for _, tt := range []struct{ name, after, want string }{
		{"left alone", objects, "left the route for other Agents and its policy as they were"},
		{"the route was written", strings.Replace(objects, "3", "4", 1), changed},
		{"the policy was made again", strings.Replace(objects, `"b"`, `"c"`, 1), changed},
		{"the policy is gone", `{"items":[{"kind":"HTTPRoute","metadata":{"uid":"a","generation":3}}]}`, changed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, ".", `
export BEFORE="$3" AFTER="$4"; helm() { : > "$PODFS/back"; }
wait_for_value() { :; }; list_090_caller() { :; }; assert_090_call_now() { :; }; get_upgrade_agent_field() { echo agents; }
kubectl() {
  case "$*" in
    *"patch agent upgrade-called"*) ;;
    *"get httproute/agents agentgatewaypolicy/agents -o json") if [ -e "$PODFS/back" ]; then echo "$AFTER"; else echo "$BEFORE"; fi ;;
    *) echo "unexpected kubectl call: $*" >&2; return 2 ;;
  esac
}
put_090_operator_back 2>&1`, objects, tt.after)
			if (err != nil) != (tt.want == changed) || !strings.Contains(out, tt.want) {
				t.Fatalf("want %q; got %v\n%s", tt.want, err, out)
			}
		})
	}
}

// #394. The recovery counts only if v0.9.0 really refused the old record, and
// HEAD brought the tools back with no edit to the Agent. Each filter changes
// what kubectl reads of the Agent created again: on v0.9.0, and once HEAD runs.
func TestUpgrade090Recreated(t *testing.T) {
	const nothingToRecover = "so there is nothing to recover from"
	const notBack = "TEST 7 FAIL: ToolPolicyApplied did not reach True with no edit to the Agent created again"
	const other = "was edited or has another revision"
	for _, tt := range []struct{ name, before, after, want string }{
		{"as fixed", ".", ".", "PASS: the tool of the Agent created again, after the upgrade: served"},
		{"v0.9.0 has the tools", `.status = "True" | .reason = "Accepted"`, ".", nothingToRecover},
		{"v0.9.0 refuses for another reason", `.reason = "BackendUnavailable"`, ".", nothingToRecover},
		{"v0.9.0 refuses another record", `.message = "tool material other does not match"`, ".", nothingToRecover},
		{"v0.9.0 took the record over", `.owner = "uid-2"`, ".", nothingToRecover},
		{"HEAD still refuses the record", ".", `.status = "False"`, notBack},
		{"the Agent was edited", ".", `.generation = 2`, other},
		{"the Agent was created a third time", ".", `.uid = "uid-3"`, other},
		{"the Agent has another revision", ".", `.digest = "other"`, other},
		{"the record names the deleted Agent", ".", `.owner = "uid-1"`, "still names the deleted Agent"},
		{"the route names no host", ".", `.host = ""`, "tool route names no host"},
		{"the tool does not answer", ".", `.answer = "refused"`, "expected served from the tool route"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run090(t, ".", `
export BEFORE="$3" AFTER="$4" IMAGE=head UPGRADE_TEST="TEST 7" RESPONDER_090_IMAGE=responder
upgrade_to_head() { : > "$PODFS/head"; }
get_operator_image() { echo head; }
dump_upgrade_tool_policy() { :; }
# TOOL_HOST is the name that the Agent's own route holds.
probe_080_tool() { [ "$TOOL_HOST" = tool-host ] && field .answer; }
field() {
  local uid filter=. state
  uid=uid-$(wc -l < "$PODFS/created")
  state=$(jq -n --arg uid "$uid" '{uid: $uid, owner: "uid-1", generation: 1, digest: "d", host: "tool-host", answer: "served",
    status: "True", reason: "Accepted", message: ""}')
  if [ -e "$PODFS/head" ]; then state=$(jq '.owner = .uid' <<< "$state") filter=$AFTER
  elif [ "$uid" = uid-2 ]; then
    state=$(jq '.status = "False" | .reason = "ToolPolicyUnverifiable" | .message = "tool material record does not match"' <<< "$state") filter=$BEFORE
  fi
  jq -r "$filter | $1" <<< "$state"
}
kubectl() {
  case "$*" in
    *"-n default create -f -") echo >> "$PODFS/created"; grep -q "^  name: upgrade-recreated$" ;;
    *"-n default delete agent upgrade-recreated"*) ;;
    *"get configmap record -o json") jq -n --arg owner "$(field .owner)" '{metadata: {labels: {"assayd.dev/agent-uid": $owner}}}' ;;
    *"get httproute tool-route -o jsonpath={.spec.hostnames[0]}") field .host ;;
    *"get agent upgrade-recreated -o jsonpath="*)
      case "$*" in
        *"'ToolPolicyApplied')].status}") field .status ;;
        *"'ToolPolicyApplied')].reason}") field .reason ;;
        *"'ToolPolicyApplied')].message}") field .message ;;
        *"={.status.toolPolicy.materialName}") echo record ;;
        *"={.status.toolPolicy.routeName}") echo tool-route ;;
        *"={.status.activeRevisionDigest}") field .digest ;;
        *"={.metadata.uid}") field .uid ;;
        *"={.metadata.uid}/{.metadata.generation}") field '"\(.uid)/\(.generation)"' ;;
        *) echo "unexpected field: $*" >&2; return 2 ;;
      esac ;;
    *) echo "unexpected kubectl call: $*" >&2; return 2 ;;
  esac
}
recover_090_tools 2>&1`, tt.before, tt.after)
			if (err != nil) == strings.HasPrefix(tt.want, "PASS") || !strings.Contains(out, tt.want) {
				t.Fatalf("want %q; got %v\n%s", tt.want, err, out)
			}
		})
	}
}

// run090 sources the upgrade script over a stub cluster of two Agents, changed
// by a jq filter, and runs the given shell with args from $3 on.
func run090(t *testing.T, change, shell string, args ...string) (string, error) {
	t.Helper()
	argv := append([]string{"-s", "--", filepath.Join(repoRoot(t), "hack", "upgrade-test.sh"), change}, args...)
	cmd := exec.Command("bash", argv...)
	cmd.Stdin = strings.NewReader(`
set -euo pipefail
source "$1"
export ACTIVE_KUBECONFIG=/fake/kubeconfig CHANGE="$2"
GATEWAY_NS=assayd-gateway
CLUSTER=$(jq -n '
  def object($ns; $name): {metadata: {namespace: $ns, name: $name, uid: "\($name)-uid", generation: 1, resourceVersion: "1"}, spec: {host: $name}};
  def pair($ns): [object($ns; "one"), object($ns; "two")];
  {agents: (pair("default") | map(.status = {activeRevision: "r", activeRevisionDigest: "d", conditions: [{type: "Ready", status: "True"}]})),
   deploy: pair("assayd-run-default"), pods: pair("assayd-run-default"),
   httproute: (pair("assayd-run-default") + pair("assayd-gateway")),
   agentgatewaypolicy: (pair("assayd-run-default") + pair("assayd-gateway"))}')
PODFS=$(mktemp -d)
trap 'rm -rf "$PODFS"' EXIT
mkdir "$PODFS/agents"
echo own-token > "$PODFS/agents/called.host"
echo tool-token > "$PODFS/tool"
: > "$PODFS/sent"
export PODFS RESPONSE= NEXT=
# curl, in the caller's Pod.
curl() {
  local header
  header=$(cat)
  header=${header#'header = "Authorization: Bearer '}
  header=${header%'"'}
  echo "sent ${header:-nothing} to $(sed 's/.*Host: \([^ ]*\) .*/\1/' <<< "$*")" >> "$PODFS/sent"
  # NEXT, when set, answers every call after the first.
  [ "$(wc -l < "$PODFS/sent")" -le 1 ] || RESPONSE=${NEXT:-$RESPONSE}
  [ -n "$RESPONSE" ] || return 7
  printf '%s' "$RESPONSE"
}
export -f curl
sleep() { SECONDS=$((SECONDS + 301)); }
kubectl() {
  [[ "$1 $2 $3" == "--kubeconfig /fake/kubeconfig --request-timeout="* ]] || return 2
  shift 3
  local kind
  case "$*" in
    "-n default get agents -o json") kind=agents ;;
    "-n assayd-run-default get deploy -o json") kind=deploy ;;
    "-n assayd-run-default get pods -o json") kind=pods ;;
    "get httproute -A -o json") kind=httproute ;;
    "get agentgatewaypolicy -A -o json") kind=agentgatewaypolicy ;;
    "-n assayd-run-default exec -i upgrade-caller-copy -- sh -c "*)
      shift 7
      ASSAYD_AGENT_TOKEN_DIR=$PODFS/agents ASSAYD_TOOL_TOKEN_FILE=$PODFS/tool ASSAYD_AGENT_GATEWAY_URL=http://gateway bash "$@"
      return ;;
    "-n assayd-run-default create token assayd-agent-upgrade-caller --audience="*) echo "minted-for-${6#--audience=}"; return ;;
    "get agent upgrade-called -o jsonpath={.status.activeRevision}" | "get agent upgrade-caller -o jsonpath={.status.activeRevision}") echo r; return ;;
    "-n assayd-run-default get service -l assayd.dev/agent=upgrade-calle"[dr]",assayd.dev/revision=r -o json")
      jq -n --arg name "$(sed 's/.*agent=\([^,]*\),.*/\1/' <<< "$*")-r" '{items: [{metadata: {name: $name}}]}'; return ;;
    "-n assayd-run-default exec upgrade-caller-copy -- curl "*" http://upgrade-called-r:8080/message:send") printf '%s' "$DIRECT"; return ;;
    "-n assayd-run-default exec upgrade-caller-copy -- curl "*'"metadata":{"callAgent":"upgrade-called"}'*" http://upgrade-caller-r:8080/message:send") printf '%s' "$RELAYED"; return ;;
    *) echo "unexpected kubectl call: $*" >&2; return 2 ;;
  esac
  jq --arg kind "$kind" "$CHANGE | {items: .[\$kind]}" <<< "$CLUSTER"
}
` + shell)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TEST 8 over a stub cluster whose operator does what design 38 says, and then
// over ones that each do one thing wrong after the upgrade. The filter in
// change is over what kubectl reads back once HEAD runs.
func TestRollbackUpgrade(t *testing.T) {
	const pinned = `if .metadata.name == "upgrade-pinned" then %s else . end`
	const unpinned = `if .metadata.name == "upgrade-unpinned" then %s else . end`
	const rotated = `if .metadata.name == "upgrade-rotated" then %s else . end`
	const refused = `if .status.conditions[1].reason == "PinnedRevisionNotEligible" then %s else . end`
	const secretRefused = `if .status.conditions[1].reason == "PinnedSecretChanged" then %s else . end`
	const kept, secretKept = "TEST 8 FAIL: HEAD does not keep serving the revision upgrade-pinned", "TEST 8 FAIL: HEAD does not keep serving the revision upgrade-rotated"
	const secretNotRefused = "TEST 8 FAIL: a new pin to a revision whose Secret has changed was not refused"
	const served = "PASS: upgrade-pinned still serves its pinned revision"
	const notRefused = "TEST 8 FAIL: a new pin to a revision with no recorded pass was not refused"
	for _, tt := range []struct{ name, change, workload, want string }{
		{"as designed", ".", ".", "PASS: with spec.gates removed, as the refusal advises, the same pin is served"},
		{"the serving pin is refused", fmt.Sprintf(pinned, `.status.conditions[1] = {type: "Degraded", status: "True", reason: "PinnedRevisionNotEligible"}`), ".", kept},
		{"the serving pin is dropped", fmt.Sprintf(pinned, `.status.activeRevisionDigest = "d-second"`), ".", kept},
		{"the pinned Agent is not Ready", fmt.Sprintf(pinned, `.status.conditions[0].status = "False"`), ".", kept},
		{"HEAD never reconciles the pinned Agent", fmt.Sprintf(pinned, `.status.observedGeneration = 3`), ".", kept},
		{"the pinned Pods are replaced", ".", `if .items[0].metadata.uid == "pods-d-first" then .items[0].metadata.uid = "other" else . end`, "TEST 8 FAIL: upgrade-pinned's pinned Deployment or its Pods changed"},
		{"the pinned Deployment is written", ".", `if .items[0].metadata.uid == "deploy-d-first" then .items[0].metadata.generation = 3 else . end`, "TEST 8 FAIL: upgrade-pinned's pinned Deployment or its Pods changed"},
		{"HEAD gives no Deployment the window", ".", `del(.items[0].spec.minReadySeconds)`, "TEST 8 FAIL: HEAD did not write the 10-second window onto each of the 1 Deployments"},
		{"the pin whose Secret changed is refused", fmt.Sprintf(rotated, `if .spec.pin == .status.activeRevisionDigest then .status.conditions[1] = {type: "Degraded", status: "True", reason: "PinnedSecretChanged"} else . end`), ".", secretKept},
		{"the pin whose Secret changed is dropped", fmt.Sprintf(rotated, `.status.activeRevisionDigest = "d-second-after"`), ".", secretKept},
		{"the Pods of the pin whose Secret changed are replaced", ".", `if .items[0].metadata.uid == "pods-d-first-before" then .items[0].metadata.uid = "other" else . end`, "TEST 8 FAIL: upgrade-rotated's pinned Deployment or its Pods changed"},
		{"clearing the pin serves nothing new", fmt.Sprintf(rotated, `if .spec.pin == null then .status.activeRevisionDigest = "d-first-before" else . end`), ".", "TEST 8 FAIL: upgrade-rotated did not serve its own spec once the pin was cleared"},
		{"a new pin to a changed Secret is served", fmt.Sprintf(secretRefused, `.status.activeRevisionDigest = "d-first-before" | del(.status.conditions[1])`), ".", secretNotRefused},
		{"a new pin to a changed Secret is refused for another reason", fmt.Sprintf(secretRefused, `.status.conditions[1].reason = "PinnedRevisionNotEligible"`), ".", secretNotRefused},
		{"a new pin to a changed Secret is refused and not Ready", fmt.Sprintf(secretRefused, `.status.conditions[0].status = "False"`), ".", secretNotRefused},
		{"a new pin is served", fmt.Sprintf(unpinned, `.status = {observedGeneration: .status.observedGeneration, activeRevisionDigest: "d-first", activeRevision: "d-first", conditions: [{type: "Ready", status: "True"}]}`), ".", notRefused},
		{"refused for another reason", fmt.Sprintf(refused, `.status.conditions[1].reason = "ReleasePinUnresolvable"`), ".", notRefused},
		{"refused and not Ready", fmt.Sprintf(refused, `.status.conditions[0].status = "False"`), ".", notRefused},
		{"refused and the active Pods are replaced", ".", `if .items[0].metadata.uid == "pods-d-second" then .items[0].metadata.uid = "other" else . end`, "TEST 8 FAIL: the active Deployment or its Pods changed"},
		{"the refusal gives no way out", fmt.Sprintf(refused, `.status.conditions[1].message = "no Passed verdict is recorded for it"`), ".", `TEST 8 FAIL: the refusal does not say "clear the pin and revert the spec"`},
		{"the way out does not work", `if .spec.pin == "d-first" and (.spec.gates | not) then .status.activeRevisionDigest = "d-second" else . end`, ".", "TEST 8 FAIL: the same pin was not served once spec.gates was removed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-s", "--", filepath.Join(repoRoot(t), "hack", "upgrade-test.sh"), tt.change, tt.workload)
			cmd.Stdin = strings.NewReader(rollbackStub)
			out, err := cmd.CombinedOutput()
			if (err != nil) != strings.Contains(tt.want, "FAIL") || !strings.Contains(string(out), tt.want) {
				t.Fatalf("want %q; got %v\n%s", tt.want, err, out)
			}
			// Each fault is caught by its own check, not by an earlier one.
			if strings.HasPrefix(tt.want, notRefused) && !strings.Contains(string(out), served) {
				t.Fatalf("the pinned Agent's check did not pass first:\n%s", out)
			}
			if tt.want == secretNotRefused && !strings.Contains(string(out), "PASS: upgrade-rotated still serves its pinned revision") {
				t.Fatalf("the check that the pin is kept did not pass first:\n%s", out)
			}
		})
	}
}

const rollbackStub = `
set -euo pipefail
source "$1"
CHANGE="$2" WORKLOAD="$3"
ACTIVE_KUBECONFIG=/fake/kubeconfig TMPDIR_RUN=$(mktemp -d) IMAGE=head UPGRADE_TEST="TEST 8"
trap 'rm -rf "$TMPDIR_RUN"' EXIT
CHART_090_DIR="$TMPDIR_RUN" VERIFIED_ROLLBACK=
HEAD_RUNS=$TMPDIR_RUN/head
create_kind_cluster_with_image() { :; }
load_operator_image() { :; }
wait_for_deployment() { :; }
assert_upgrade_values_unchanged() { :; }
helm() { :; }
upgrade_to_head() { touch "$HEAD_RUNS"; }
get_operator_image() { if [ -e "$HEAD_RUNS" ]; then echo head; else echo "ghcr.io/quinyte/assayd-operator@${OPERATOR_090_DIGEST}"; fi; }
sleep() { SECONDS=$((SECONDS + 301)); }

# The operator. An edit to an Agent is judged at once: v0.9.0 serves any pin,
# HEAD refuses one that is not already served, on a gated Agent and on one whose
# Secret has changed since. upgrade-rotated's digest ends in its Secret's token.
reconcile() {
  local file="$TMPDIR_RUN/$1" head=false
  if [ -e "$HEAD_RUNS" ]; then head=true; fi
  jq --argjson head "$head" --arg token "$(cat "$TMPDIR_RUN/token")" '
    (if .metadata.name == "upgrade-rotated" then "-" + $token else "" end) as $suffix |
    .metadata.generation += 1 | .status.observedGeneration = .metadata.generation |
    .status.conditions = [{type: "Ready", status: "True"}] |
    if .spec.pin == null then .status.activeRevisionDigest = "d-" + .spec.release + $suffix
    elif $head and .spec.pin != .status.activeRevisionDigest and (.spec.pin | endswith($suffix) | not) then
      .status.conditions += [{type: "Degraded", status: "True", reason: "PinnedSecretChanged"}]
    elif $head and .spec.gates and .spec.pin != .status.activeRevisionDigest then
      .status.conditions += [{type: "Degraded", status: "True", reason: "PinnedRevisionNotEligible",
        message: "no Passed verdict is recorded for it. To recover, clear the pin and revert the spec; or leave the pin in place and remove spec.gates"}]
    else .status.activeRevisionDigest = .spec.pin end |
    .status.activeRevision = .status.activeRevisionDigest' "$file" > "$file.new"
  mv "$file.new" "$file"
}
edit() {
  local file="$TMPDIR_RUN/$1"
  jq "$2" "$file" > "$file.new"
  mv "$file.new" "$file"
  reconcile "$1"
}
read_agent() {
  if [ -e "$HEAD_RUNS" ]; then jq "$CHANGE" "$TMPDIR_RUN/$1"; else cat "$TMPDIR_RUN/$1"; fi
}
workload() {
  local filter=.
  # HEAD's one write to a Deployment is the window.
  if [ -e "$HEAD_RUNS" ]; then filter=".items[0].metadata.generation = 2 | .items[0].spec.minReadySeconds = 10 | ($WORKLOAD)"; fi
  jq -n --arg uid "$1-${2##*revision=}" "{items: [{metadata: {uid: \$uid, generation: 1}, spec: {}}]} | $filter"
}
kubectl() {
  local args="$*" body name
  args=${args#"--kubeconfig /fake/kubeconfig "}
  args=${args#--request-timeout=??s }
  args=${args% --request-timeout=10s}
  case "$args" in
    "apply -f -")
      body=$(cat)
      if [[ "$body" == *"kind: EvalSuite"* ]]; then return; fi
      if [[ "$body" == *"kind: Secret"* ]]; then sed -n 's/^  token: "\(.*\)"$/\1/p' <<< "$body" > "$TMPDIR_RUN/token"; return; fi
      name=$(sed -n 's/^  name: //p' <<< "$body")
      [ -e "$TMPDIR_RUN/$name" ] || jq -n --arg name "$name" '{metadata: {name: $name, generation: 0}, spec: {}, status: {}}' > "$TMPDIR_RUN/$name"
      edit "$name" ".spec.release = $(sed -n '/RELEASE/{n;s/.*value: //p;}' <<< "$body")" ;;
    "apply --server-side --force-conflicts -f charts/assayd/crds/") : ;;
    "patch agent "*" --type=merge -p "*)
      edit "$(cut -d' ' -f3 <<< "$args")" "${args#* -p } as \$p | .spec += (if \$p.spec.gates then {gates: true} else {} end) + (if \$p.spec | has(\"release\") then {pin: \$p.spec.release.targetRevisionDigest} else {} end)" ;;
    "patch agent "*" --type=json -p "*'"op":"remove","path":"/spec/gates"'*)
      edit "$(cut -d' ' -f3 <<< "$args")" ".spec.gates = false" ;;
    "get agent "*" -o json") read_agent "$(cut -d' ' -f3 <<< "$args")" ;;
    "get agent "*"-o jsonpath={.status.activeRevision}") read_agent "$(cut -d' ' -f3 <<< "$args")" | jq -r .status.activeRevision ;;
    "get agent "*"-o jsonpath={.status.conditions"*"Degraded"*"].message}") read_agent "$(cut -d' ' -f3 <<< "$args")" | jq -r '.status.conditions[] | select(.type == "Degraded") | .message' ;;
    "-n assayd-run-default get deploy -o json") workload deploy revision=any ;;
    "get deploy -A -l "*) workload deploy "${args% -o json}" ;;
    "get pods -A -l "*) workload pods "${args% -o json}" ;;
    *) echo "unexpected kubectl call: $args" >&2; return 2 ;;
  esac
}
run_rollback_upgrade
[ "$VERIFIED_ROLLBACK" = yes ]
`

// The checkout's CRDs may add to the published release's and change nothing
// they already say.
func TestAssertCrdsOnlyAdd(t *testing.T) {
	root := repoRoot(t)
	crds := filepath.Join(root, "charts", "assayd", "crds")
	agents, err := os.ReadFile(filepath.Join(crds, "assayd.dev_agents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	first, rest, _ := strings.Cut(string(agents), "\n")
	oneBinding := `                - message: 'spec.tools holds at most one binding in this release (design
                    30): native tool policy compiles one binding. Remove the extra
                    bindings.'
                  rule: self.size() <= 1
`
	pinText := `                      On an Agent that declares spec.gates, with the EvalSuite CRD installed, a
                      pin to the candidate the gate is evaluating — the revision the current
                      spec mints, with its env sources' content — is refused with
                      Degraded=True/PinnedRevisionNotEligible and nothing is rolled back. So
                      is a pin to a revision status.eval.failed[] records against the suite
                      in force, except while that suite is missing or cannot be read, when
                      there is nothing to check against and the pin is admitted; an Agent CRD
                      too old to keep status.eval keeps no failed[], so there the pin is
                      admitted too. Any other pin is served without evaluation, under
                      GatesBypassed=True/PinnedRollback. A pin admitted and not yet serving is
                      judged again on each pass, so a suite edited to one it failed refuses
                      it. A pin to the revision already serving is never refused, and reads
                      GatesBypassed only while status.eval's pair records no Passed verdict
                      for it (design 16 Q5, A25.5).
`
	passedText := `                      Passed verdict is recorded for a revision, never to decide a promotion.
`
	for _, tt := range []struct {
		name string
		// published is what the release's Agent CRD said.
		published string
		extraFile bool
		want      string
	}{
		{name: "identical", published: string(agents)},
		{name: "the checkout adds a line", published: rest},
		{name: "the checkout removes a line", published: string(agents) + "removed: true\n", want: "change or remove"},
		{name: "the checkout changes a line", published: first + "x\n" + rest, want: "change or remove"},
		{name: "the checkout replaces the rule for at most one tool binding", published: string(agents) + oneBinding},
		{name: "the checkout replaces that rule and removes a line", published: string(agents) + oneBinding + "removed: true\n", want: "change or remove"},
		{name: "the checkout replaces a rule that only looks like it", published: string(agents) + strings.Replace(oneBinding, "<= 1", "<= 2", 1), want: "change or remove"},
		{name: "the checkout replaces all three texts, as since v0.8.0", published: string(agents) + pinText + oneBinding + passedText},
		{name: "the checkout replaces the two descriptions", published: string(agents) + pinText + passedText},
		{name: "the checkout replaces half of a description", published: string(agents) + pinText[strings.Index(pinText, "\n")+1:], want: "change or remove"},
		{name: "the checkout replaces a description twice", published: string(agents) + pinText + passedText + pinText, want: "change or remove"},
		{name: "the checkout replaces a description and removes a line", published: string(agents) + pinText + "removed: true\n", want: "change or remove"},
		{name: "the checkout drops a file", published: string(agents), extraFile: true, want: "CRD files differ"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			published := t.TempDir()
			files, err := filepath.Glob(filepath.Join(crds, "*"))
			if err != nil {
				t.Fatal(err)
			}
			write := func(name, data string) {
				if err := os.WriteFile(filepath.Join(published, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range files {
				data, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				write(filepath.Base(f), string(data))
			}
			write("assayd.dev_agents.yaml", tt.published)
			if tt.extraFile {
				write("assayd.dev_dropped.yaml", "")
			}
			out, err := exec.Command("bash", "-c", `set -euo pipefail; source "$1"; assert_crds_only_add "$2" "$3"`, "--",
				filepath.Join(root, "hack", "upgrade-test.sh"), crds, published).CombinedOutput()
			if (err != nil) != (tt.want != "") || !strings.Contains(string(out), tt.want) {
				t.Fatalf("want failure %q, got %v\n%.2000s", tt.want, err, out)
			}
		})
	}
}

// The repair witness counts ToolPolicyApplied only when it was re-derived:
// True, with a lastTransitionTime later than the one held before the deletion.
// A condition carried forward unchanged, or one that is not True, is not fresh.
func TestGetFreshToolPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, status, transition string
		fresh                    bool
	}{
		{"carried forward", "True", "2026-12-11T10:00:00Z", false},
		{"re-derived", "True", "2026-12-11T10:00:05Z", true},
		{"later but not True", "False", "2026-12-11T10:00:05Z", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-s", "--", filepath.Join(repoRoot(t), "hack", "upgrade-test.sh"), tt.status, tt.transition)
			cmd.Stdin = strings.NewReader(`
set -euo pipefail
source "$1"
export ACTIVE_KUBECONFIG=/fake/kubeconfig
STATUS="$2" TRANSITION="$3"
kubectl() {
  printf '{"status":{"conditions":[{"type":"ToolPolicyApplied","status":"%s","lastTransitionTime":"%s"}]}}' "$STATUS" "$TRANSITION"
}
get_fresh_tool_policy 2026-12-11T10:00:00Z
`)
			out, err := cmd.CombinedOutput()
			got := err == nil && strings.TrimSpace(string(out)) == "fresh"
			if got != tt.fresh {
				t.Fatalf("fresh=%t, want %t; err=%v output=%q", got, tt.fresh, err, out)
			}
		})
	}
}
