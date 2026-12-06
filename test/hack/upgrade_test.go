// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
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
	t.Run("only created clusters reported", func(t *testing.T) {
		tempDir := t.TempDir()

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
	})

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
	// Look for the "surviving clusters and kubeconfigs kept" message AND the cluster name.
	if !strings.Contains(string(out), "surviving clusters and kubeconfigs kept") {
		t.Errorf("expected 'surviving clusters and kubeconfigs kept' in output (requires CLUSTER_1_CREATED=true before cluster-info); cluster=%s, output:\n%s", strings.TrimSpace(string(clusterName)), out)
	}

	// Also verify the specific cluster is listed
	if !strings.Contains(string(out), "CLUSTER_1="+strings.TrimSpace(string(clusterName))) {
		t.Errorf("expected cluster name in KEEP=1 output; got:\n%s", out)
	}
}
