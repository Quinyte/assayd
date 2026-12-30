// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package examples validates that the examples/ directory stays honest: each
// YAML decodes to the real API types with no unknown fields, the image is
// pinned by digest, and the suite expectations match what the responder
// returns. Mutation-checked per AGENTS.md rule 1.
package examples

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The published image, pinned by digest. echo-image.yml publishes from main.
const publishedDigest = "sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21"
const publishedImage = "ghcr.io/quinyte/assayd-echo@" + publishedDigest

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

func examplesDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "examples")
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(examplesDir(t), name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

// decodeAgent decodes a YAML file to an Agent, with strict decoding that
// fails on unknown fields.
func decodeAgent(t *testing.T, name string) *assaydv1alpha1.Agent {
	t.Helper()
	data := readFile(t, name)
	var a assaydv1alpha1.Agent
	if err := yaml.UnmarshalStrict(data, &a); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return &a
}

// decodeSuite decodes a YAML file to an EvalSuite, with strict decoding that
// fails on unknown fields.
func decodeSuite(t *testing.T, name string) *assaydv1alpha1.EvalSuite {
	t.Helper()
	data := readFile(t, name)
	var s assaydv1alpha1.EvalSuite
	if err := yaml.UnmarshalStrict(data, &s); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return &s
}

// digestPattern matches <registry>/<repo>@sha256:<64 hex chars>.
var digestPattern = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[0-9a-f]{64}$`)

// T1. The echo-agent.yaml decodes to a valid Agent with no unknown fields,
// and the image is pinned by the expected digest.
func TestEchoAgentDecodesAndImageIsPinned(t *testing.T) {
	a := decodeAgent(t, "echo-agent.yaml")

	if a.Spec.Runtime == nil {
		t.Fatal("agent has no runtime")
	}
	img := a.Spec.Runtime.Image
	if !digestPattern.MatchString(img) {
		t.Errorf("image %q is not pinned by digest (expected @sha256:<64 hex>)", img)
	}
	if img != publishedImage {
		t.Errorf("image is %q, want %q (the digest published by echo-image.yml)", img, publishedImage)
	}
}

// T2. Both Agent manifests reference the suite by its actual metadata.name.
func TestAgentsGateOnTheSuite(t *testing.T) {
	suite := decodeSuite(t, "echo-suite.yaml")
	suiteName := suite.Name
	if suiteName == "" {
		t.Fatal("echo-suite.yaml has no metadata.name")
	}

	for _, agentFile := range []string{"echo-agent.yaml", "bad-revision.yaml"} {
		a := decodeAgent(t, agentFile)
		if len(a.Spec.Gates) == 0 {
			t.Errorf("%s has no gates", agentFile)
			continue
		}
		if a.Spec.Gates[0].EvalSuiteRef != suiteName {
			t.Errorf("%s gate references %q, want %q (from echo-suite.yaml metadata.name)",
				agentFile, a.Spec.Gates[0].EvalSuiteRef, suiteName)
		}
	}
}

// T3. The echo-suite.yaml decodes to a valid EvalSuite with no unknown fields.
func TestEchoSuiteDecodes(t *testing.T) {
	s := decodeSuite(t, "echo-suite.yaml")

	if len(s.Spec.Dataset.Cases) == 0 {
		t.Fatal("suite has no cases")
	}
}

// T4-T7: Run the REAL responder with each manifest's env and verify the
// behavior matches what the suite expects.
func TestResponderBehaviorMatchesManifests(t *testing.T) {
	root := repoRoot(t)
	responderDir := filepath.Join(root, "test", "responder")

	// Build the responder binary once for all subtests.
	binPath := filepath.Join(t.TempDir(), "responder")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Dir = responderDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build responder: %v\n%s", err, out)
	}

	goodAgent := decodeAgent(t, "echo-agent.yaml")
	badAgent := decodeAgent(t, "bad-revision.yaml")
	suite := decodeSuite(t, "echo-suite.yaml")
	suiteCase := suite.Spec.Dataset.Cases[0]

	// T4. Both manifests target the same Agent name/namespace.
	t.Run("both manifests target the same Agent", func(t *testing.T) {
		if goodAgent.Name != badAgent.Name {
			t.Errorf("good agent name %q != bad agent name %q", goodAgent.Name, badAgent.Name)
		}
		if goodAgent.Namespace != badAgent.Namespace {
			// Both are empty (default namespace), which is fine.
			if goodAgent.Namespace != "" || badAgent.Namespace != "" {
				t.Errorf("good agent namespace %q != bad agent namespace %q",
					goodAgent.Namespace, badAgent.Namespace)
			}
		}
	})

	// T5. Good agent's card name matches the Agent name.
	t.Run("good agent card name matches Agent name", func(t *testing.T) {
		env := extractEnv(goodAgent)
		card := getCard(t, binPath, env)
		if card.Name != goodAgent.Name {
			t.Errorf("card name %q does not match Agent name %q", card.Name, goodAgent.Name)
		}
	})

	// T6. Good agent's answer passes the suite.
	t.Run("good agent passes the suite", func(t *testing.T) {
		env := extractEnv(goodAgent)
		answer := sendMessage(t, binPath, env, suiteCase.Message)
		if suiteCase.Expect.Contains != "" {
			if !strings.Contains(answer, suiteCase.Expect.Contains) {
				t.Errorf("good agent answer %q does not contain %q; suite would fail",
					answer, suiteCase.Expect.Contains)
			}
		} else if suiteCase.Expect.Equals != "" {
			if answer != suiteCase.Expect.Equals {
				t.Errorf("good agent answer %q does not equal %q; suite would fail",
					answer, suiteCase.Expect.Equals)
			}
		}
	})

	// T7. Bad agent's card name also matches the Agent name.
	t.Run("bad agent card name matches Agent name", func(t *testing.T) {
		env := extractEnv(badAgent)
		card := getCard(t, binPath, env)
		if card.Name != badAgent.Name {
			t.Errorf("card name %q does not match Agent name %q", card.Name, badAgent.Name)
		}
	})

	// T8. Bad agent's answer fails the suite.
	t.Run("bad agent fails the suite", func(t *testing.T) {
		env := extractEnv(badAgent)
		answer := sendMessage(t, binPath, env, suiteCase.Message)
		if suiteCase.Expect.Contains != "" {
			if strings.Contains(answer, suiteCase.Expect.Contains) {
				t.Errorf("bad agent answer %q still contains %q; suite would PASS, not fail",
					answer, suiteCase.Expect.Contains)
			}
		} else if suiteCase.Expect.Equals != "" {
			if answer == suiteCase.Expect.Equals {
				t.Errorf("bad agent answer %q still equals %q; suite would PASS, not fail",
					answer, suiteCase.Expect.Equals)
			}
		}
	})

	// T9. Both manifests have the same image.
	t.Run("both manifests use the same image", func(t *testing.T) {
		if goodAgent.Spec.Runtime.Image != badAgent.Spec.Runtime.Image {
			t.Errorf("good image %q != bad image %q",
				goodAgent.Spec.Runtime.Image, badAgent.Spec.Runtime.Image)
		}
	})

	// T10. Both manifests gate on the same suite.
	t.Run("both manifests gate on the same suite", func(t *testing.T) {
		if len(goodAgent.Spec.Gates) == 0 || len(badAgent.Spec.Gates) == 0 {
			t.Fatal("missing gates")
		}
		if goodAgent.Spec.Gates[0].EvalSuiteRef != badAgent.Spec.Gates[0].EvalSuiteRef {
			t.Errorf("good gate %q != bad gate %q",
				goodAgent.Spec.Gates[0].EvalSuiteRef, badAgent.Spec.Gates[0].EvalSuiteRef)
		}
	})
}

// extractEnv builds the environment variables from an Agent's spec.
func extractEnv(a *assaydv1alpha1.Agent) []string {
	var env []string
	if a.Spec.Runtime != nil {
		for _, e := range a.Spec.Runtime.Env {
			if e.Value != "" {
				env = append(env, e.Name+"="+e.Value)
			}
		}
	}
	return env
}

// responderCard is the subset of the card we need to verify.
type responderCard struct {
	Name string `json:"name"`
}

// getCard starts the responder, fetches its card, and returns it.
func getCard(t *testing.T, binPath string, env []string) responderCard {
	t.Helper()
	port := getFreePort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath)
	cmd.Env = append(os.Environ(), env...)
	cmd.Env = append(cmd.Env, fmt.Sprintf("PORT=%d", port))
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start responder: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// Wait for the responder to be ready.
	url := fmt.Sprintf("http://localhost:%d", port)
	waitForReady(t, url+"/healthz", 5*time.Second)

	resp, err := http.Get(url + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("get card: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var card responderCard
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	return card
}

// sendMessage starts the responder, sends a message, and returns the answer text.
func sendMessage(t *testing.T, binPath string, env []string, message string) string {
	t.Helper()
	port := getFreePort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath)
	cmd.Env = append(os.Environ(), env...)
	cmd.Env = append(cmd.Env, fmt.Sprintf("PORT=%d", port))
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start responder: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	url := fmt.Sprintf("http://localhost:%d", port)
	waitForReady(t, url+"/healthz", 5*time.Second)

	body := fmt.Sprintf(`{"message":{"messageId":"1","role":"ROLE_USER","parts":[{"text":%q}]}}`, message)
	req, _ := http.NewRequest("POST", url+"/message:send", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", "1.0")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out struct {
		Task *struct {
			Artifacts []struct {
				Parts []struct{ Text string }
			}
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out.Task == nil || len(out.Task.Artifacts) == 0 || len(out.Task.Artifacts[0].Parts) == 0 {
		t.Fatal("no artifact text in response")
	}
	return out.Task.Artifacts[0].Parts[0].Text
}

func getFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func waitForReady(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("responder not ready at %s within %s", url, timeout)
}

// isHex returns true if s consists entirely of lowercase hex characters.
func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
}

// T11. The api-key.sh script exists and is executable.
func TestAPIKeyScriptExists(t *testing.T) {
	path := filepath.Join(examplesDir(t), "api-key.sh")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat api-key.sh: %v", err)
	}
	if info.Mode()&0100 == 0 {
		t.Error("api-key.sh is not executable (chmod +x it)")
	}
}

// kubectlState represents the JSON state file for the unified kubectl stub.
type kubectlState struct {
	ConfigMapExists           bool     `json:"configMapExists"`
	LabelValue                string   `json:"labelValue"`
	RunNamespaces             []string `json:"runNamespaces"`
	NsDiscoveryError          string   `json:"nsDiscoveryError"`
	CreateAlreadyExists       bool     `json:"createAlreadyExists"`
	CmGetForbidden            bool     `json:"cmGetForbidden"`
	AlreadyExistsGetForbidden bool     `json:"alreadyExistsGetForbidden"`
	StderrWarning             string   `json:"stderrWarning"`
	WriteCount                int      `json:"writeCount"`
	KnownHostname             string   `json:"knownHostname"`
}

// writeKubectlState writes the state to the JSON file.
func writeKubectlState(t *testing.T, stateFile string, state kubectlState) {
	t.Helper()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := os.WriteFile(stateFile, data, 0644); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

// readKubectlState reads the state from the JSON file.
func readKubectlState(t *testing.T, stateFile string) kubectlState {
	t.Helper()
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var state kubectlState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	return state
}

// kubectlStubScript returns the unified stateful kubectl stub script.
// The stub uses a JSON state file for all configuration and tracking.
func kubectlStubScript(stateFile, logFile string) string {
	return fmt.Sprintf(`#!/bin/bash
# Unified stateful kubectl stub. All configuration is in the JSON state file.
set -euo pipefail

STATE_FILE=%q
LOG_FILE=%q

# Log argv as JSON array
printf '[' >> "$LOG_FILE"
first=1
for arg in "$@"; do
  if [[ $first -eq 0 ]]; then printf ',' >> "$LOG_FILE"; fi
  first=0
  escaped=$(printf '%%s' "$arg" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '"%%s"' "$escaped" >> "$LOG_FILE"
done
printf ']\n' >> "$LOG_FILE"

# Read state as single line for parsing
state=$(tr -d '\n' < "$STATE_FILE")
get_field() { echo "$state" | sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -1; }
get_bool() { echo "$state" | sed -n "s/.*\"$1\": *\([a-z]*\).*/\1/p" | head -1; }
get_array() { echo "$state" | sed -n "s/.*\"$1\": *\[\([^]]*\)\].*/\1/p" | tr -d '"' | tr ',' ' ' | xargs; }

cm_exists=$(get_bool configMapExists)
label_value=$(get_field labelValue)
run_ns=$(get_array runNamespaces)
ns_error=$(get_field nsDiscoveryError)
create_already=$(get_bool createAlreadyExists)
cm_forbidden=$(get_bool cmGetForbidden)
already_exists_get_forbidden=$(get_bool alreadyExistsGetForbidden)
stderr_warn=$(get_field stderrWarning)
hostname=$(get_field knownHostname)

# Extract context and namespace from args for validation
get_arg() {
  local flag="$1" i
  for ((i=1; i<=$#-1; i++)); do
    if [[ "${!i}" == "$flag" ]]; then
      local j=$((i+1))
      echo "${!j}"
      return
    fi
  done
}
context=$(get_arg "--context" "$@")
namespace=$(get_arg "-n" "$@")

# Namespace discovery
if [[ "$*" == *"get namespace"*"-l"* ]]; then
  if [[ -n "$ns_error" ]]; then
    echo "$ns_error" >&2
    exit 1
  fi
  echo "$run_ns"
  exit 0
fi

# ConfigMap GET
if [[ "$*" == *"get configmap"* && "$*" != *"patch"* ]]; then
  if [[ "$cm_forbidden" == "true" ]]; then
    echo "Error from server (Forbidden): configmaps is forbidden" >&2
    exit 1
  fi
  if [[ "$cm_exists" != "true" ]]; then
    echo "Error from server (NotFound)" >&2
    exit 1
  fi
  # ConfigMap exists. If jsonpath requested, return the label value.
  if [[ "$*" == *"jsonpath"* ]]; then
    if [[ -n "$stderr_warn" ]]; then
      echo "$stderr_warn" >&2
    fi
    echo "$label_value"
  fi
  exit 0
fi

# HTTPRoute GET
if [[ "$*" == *"get httproute"* ]]; then
  echo "$hostname"
  exit 0
fi

# ConfigMap PATCH (JSON or merge)
if [[ "$*" == *"patch configmap"* ]]; then
  # Extract the -p argument
  patch_data=""
  for ((i=1; i<=$#; i++)); do
    if [[ "${!i}" == "-p" ]]; then
      j=$((i+1))
      patch_data="${!j}"
      break
    fi
  done
  # Save patch for verification
  echo "$patch_data" > "${STATE_FILE}.patch"
  # Update write count in state
  wc=$(echo "$state" | sed -n 's/.*"writeCount": *\([0-9]*\).*/\1/p')
  wc=$((wc + 1))
  state=$(echo "$state" | sed "s/\"writeCount\": *[0-9]*/\"writeCount\": $wc/")
  echo "$state" > "$STATE_FILE"
  exit 0
fi

# ConfigMap CREATE
if [[ "$*" == *"create"*"-f"* ]]; then
  # Capture stdin
  cat > "${STATE_FILE}.create"
  if [[ "$create_already" == "true" ]]; then
    # Update state: ConfigMap now exists (race condition)
    state=$(echo "$state" | sed 's/"configMapExists": *false/"configMapExists": true/')
    state=$(echo "$state" | sed 's/"createAlreadyExists": *true/"createAlreadyExists": false/')
    # If alreadyExistsGetForbidden, next GET returns Forbidden
    if [[ "$already_exists_get_forbidden" == "true" ]]; then
      state=$(echo "$state" | sed 's/"cmGetForbidden": *false/"cmGetForbidden": true/')
    fi
    echo "$state" > "$STATE_FILE"
    echo "Error from server (AlreadyExists)" >&2
    exit 1
  fi
  # Update write count
  wc=$(echo "$state" | sed -n 's/.*"writeCount": *\([0-9]*\).*/\1/p')
  wc=$((wc + 1))
  state=$(echo "$state" | sed "s/\"writeCount\": *[0-9]*/\"writeCount\": $wc/")
  state=$(echo "$state" | sed 's/"configMapExists": *false/"configMapExists": true/')
  echo "$state" > "$STATE_FILE"
  exit 0
fi

exit 0
`, stateFile, logFile)
}

// T12-T28. Test api-key.sh with a unified stateful kubectl stub.
func TestAPIKeyScriptBehavior(t *testing.T) {
	scriptPath := filepath.Join(examplesDir(t), "api-key.sh")
	tempDir := t.TempDir()

	// Create a fake openssl that returns a predictable key.
	fakeOpenssl := filepath.Join(tempDir, "openssl")
	opensslScript := `#!/bin/bash
if [[ "$1" == "rand" ]]; then
  # Return a predictable hex string for testing
  echo "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"
  exit 0
fi
if [[ "$1" == "dgst" ]]; then
  # Compute real sha256 of stdin
  cat | /usr/bin/openssl dgst -sha256
  exit 0
fi
/usr/bin/openssl "$@"
`
	if err := os.WriteFile(fakeOpenssl, []byte(opensslScript), 0755); err != nil {
		t.Fatalf("write fake openssl: %v", err)
	}

	// Create a fake jq that JSON-encodes its input (escapes quotes and wraps in quotes).
	fakeJq := filepath.Join(tempDir, "jq")
	jqScript := `#!/bin/bash
# Read stdin and JSON-encode it as a string (escape quotes, wrap in quotes)
read -r input
# Escape backslashes first, then quotes
escaped=$(echo "$input" | sed 's/\\/\\\\/g; s/"/\\"/g')
printf '"%s"' "$escaped"
`
	if err := os.WriteFile(fakeJq, []byte(jqScript), 0755); err != nil {
		t.Fatalf("write fake jq: %v", err)
	}

	// Known hostname the fake kubectl will return. This is deliberately NOT
	// derivable from the inputs (agent name, namespace, any suffix) so the test
	// catches a script that constructs the hostname instead of reading it.
	const knownHostname = "random-xyz-9f3k2.example.test"

	// Files for the unified stateful kubectl stub.
	logFile := filepath.Join(tempDir, "kubectl.log")
	stateFile := filepath.Join(tempDir, "kubectl-state.json")
	fakeKubectl := filepath.Join(tempDir, "kubectl")

	// Legacy adapter for existing tests - uses the new unified stub.
	type fakeKubectlOpts struct {
		configMapExists           bool
		labelValue                string   // "true", "false", or ""
		runNamespaces             []string // for discovery; zero means NotFound behavior
		nsDiscoveryError          string   // "Forbidden", "" (success), etc.
		createAlreadyExists       bool
		cmGetForbidden            bool
		alreadyExistsGetForbidden bool // GET after AlreadyExists returns Forbidden
		stderrWarning             string
	}

	writeFakeKubectl := func(opts fakeKubectlOpts) {
		// Write state file for the unified kubectl stub.
		state := kubectlState{
			ConfigMapExists:           opts.configMapExists,
			LabelValue:                opts.labelValue,
			RunNamespaces:             opts.runNamespaces,
			NsDiscoveryError:          opts.nsDiscoveryError,
			CreateAlreadyExists:       opts.createAlreadyExists,
			CmGetForbidden:            opts.cmGetForbidden,
			AlreadyExistsGetForbidden: opts.alreadyExistsGetForbidden,
			StderrWarning:             opts.stderrWarning,
			WriteCount:                0,
			KnownHostname:             knownHostname,
		}
		writeKubectlState(t, stateFile, state)
		// Write the unified kubectl stub script.
		if err := os.WriteFile(fakeKubectl, []byte(kubectlStubScript(stateFile, logFile)), 0755); err != nil {
			t.Fatalf("write fake kubectl: %v", err)
		}
	}

	// Helper to create opts with common defaults.
	makeOpts := func(configMapExists bool, labelValue string, runNamespaces ...string) fakeKubectlOpts {
		return fakeKubectlOpts{
			configMapExists: configMapExists,
			labelValue:      labelValue,
			runNamespaces:   runNamespaces,
		}
	}

	// File paths derived from state file.
	patchFile := stateFile + ".patch"
	createFile := stateFile + ".create"

	runScript := func(args ...string) (string, error) {
		// Clear the log and derived files.
		if err := os.WriteFile(logFile, nil, 0644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(patchFile)
		_ = os.Remove(createFile)
		cmd := exec.Command("bash", append([]string{scriptPath}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+tempDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// readLogCalls parses the log file into a slice of kubectl calls (each a []string of args).
	readLogCalls := func() [][]string {
		data, _ := os.ReadFile(logFile)
		var calls [][]string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var args []string
			if err := json.Unmarshal([]byte(line), &args); err != nil {
				// Fall back to treating line as raw text for backwards compat.
				calls = append(calls, []string{line})
				continue
			}
			calls = append(calls, args)
		}
		return calls
	}

	readPatch := func() string {
		data, _ := os.ReadFile(patchFile)
		return string(data)
	}

	// findCallWith returns the first call containing all the given substrings.
	findCallWith := func(calls [][]string, substrs ...string) []string {
	outer:
		for _, call := range calls {
			joined := strings.Join(call, " ")
			for _, s := range substrs {
				if !strings.Contains(joined, s) {
					continue outer
				}
			}
			return call
		}
		return nil
	}

	// getArgValue returns the value of a flag (e.g., getArgValue(call, "-n") returns the namespace).
	getArgValue := func(call []string, flag string) string {
		for i, arg := range call {
			if arg == flag && i+1 < len(call) {
				return call[i+1]
			}
			// Handle --flag=value form
			if strings.HasPrefix(arg, flag+"=") {
				return strings.TrimPrefix(arg, flag+"=")
			}
		}
		return ""
	}

	// T12. Script refuses to run without --context (no kubectl calls at all).
	// MINOR 11: also verify the diagnostic message.
	t.Run("refuses without context", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-default"))
		out, err := runScript("--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail without --context")
		}
		if !strings.Contains(out, "--context is required") {
			t.Errorf("error should say --context is required; got:\n%s", out)
		}
		if calls := readLogCalls(); len(calls) > 0 {
			t.Errorf("kubectl was called without --context: %v", calls)
		}
	})

	// T13. Every kubectl call carries --context. Requires a successful run and
	// non-empty call trace (B5 fix: the test must run to completion).
	t.Run("all calls have context", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-myns"))
		out, err := runScript("--context", "test-ctx", "--namespace", "myns", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		calls := readLogCalls()
		if len(calls) == 0 {
			t.Fatal("expected non-empty call trace")
		}
		for _, call := range calls {
			ctx := getArgValue(call, "--context")
			if ctx != "test-ctx" {
				t.Errorf("kubectl call has --context=%q, want test-ctx: %v", ctx, call)
			}
		}
	})

	// T14. The script uses the product's key source label.
	// B5a: the label is now in the YAML passed to create -f -.
	t.Run("uses product label", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-default"))
		_, _ = runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		// The label is in the YAML stdin captured by the fake kubectl.
		createData, err := os.ReadFile(createFile)
		if err != nil {
			t.Fatalf("read create stdin: %v", err)
		}
		if !strings.Contains(string(createData), "assayd.dev/api-keys") {
			t.Errorf("script does not use product label assayd.dev/api-keys=true in create:\n%s", createData)
		}
		// Verify the label value is "true", not "false" or something else.
		if !strings.Contains(string(createData), "\"true\"") {
			t.Errorf("label value should be \"true\"; got:\n%s", createData)
		}
	})

	// T15. Second invocation patches (doesn't replace) and uses JSON-encoded string.
	// B5b: existing ConfigMap must have the label.
	t.Run("second invocation patches with JSON-encoded string", func(t *testing.T) {
		const (
			givenContext   = "test-ctx"
			givenNamespace = "payments"
			wantRunNS      = "assayd-run-payments"
			wantConfigMap  = "assayd-api-keys"
		)
		writeFakeKubectl(makeOpts(true, "true", wantRunNS)) // ConfigMap exists with label
		out, err := runScript("--context", givenContext, "--namespace", givenNamespace, "--agent", "echo")
		if err != nil {
			t.Errorf("second invocation failed: %v\n%s", err, out)
		}
		calls := readLogCalls()

		// Find the patch call and verify EXACT values.
		patchCall := findCallWith(calls, "patch", "configmap")
		if patchCall == nil {
			t.Fatalf("no patch configmap call in log: %v", calls)
		}

		// Verify --context is EXACTLY the given value.
		gotContext := getArgValue(patchCall, "--context")
		if gotContext != givenContext {
			t.Errorf("patch --context = %q, want %q", gotContext, givenContext)
		}

		// Verify -n is EXACTLY the run namespace.
		gotNS := getArgValue(patchCall, "-n")
		if gotNS != wantRunNS {
			t.Errorf("patch -n = %q, want %q", gotNS, wantRunNS)
		}

		// Verify the resource name is EXACTLY the ConfigMap name.
		// The call looks like: ["--context", "ctx", "-n", "ns", "patch", "configmap", "name", ...]
		// Find the position after "configmap" to get the resource name.
		var gotConfigMap string
		for i, arg := range patchCall {
			if arg == "configmap" && i+1 < len(patchCall) {
				gotConfigMap = patchCall[i+1]
				break
			}
		}
		if gotConfigMap != wantConfigMap {
			t.Errorf("patch configmap name = %q, want %q", gotConfigMap, wantConfigMap)
		}

		// Decode the patch payload and verify data values are JSON-encoded strings.
		patchPayload := readPatch()
		if patchPayload == "" {
			t.Fatal("no patch payload captured")
		}

		var patch struct {
			Data map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal([]byte(patchPayload), &patch); err != nil {
			t.Fatalf("decode patch payload: %v\npayload: %s", err, patchPayload)
		}

		// The patch must add exactly one new entry.
		if len(patch.Data) != 1 {
			t.Errorf("patch.Data has %d entries, want exactly 1", len(patch.Data))
		}

		// Extract the generated key from script output to verify the hash.
		// The script prints: "API Key (save this — it is not stored anywhere):\n  <key>"
		var generatedKey string
		for _, line := range strings.Split(out, "\n") {
			trimmed := strings.TrimSpace(line)
			// The key is 64 hex chars on a line by itself (after trimming).
			if len(trimmed) == 64 && isHex(trimmed) {
				generatedKey = trimmed
				break
			}
		}
		if generatedKey == "" {
			t.Fatalf("could not find generated key in output:\n%s", out)
		}

		// Compute expected hash: sha256:<hex(sha256(key))>
		h := sha256.Sum256([]byte(generatedKey))
		expectedHash := "sha256:" + hex.EncodeToString(h[:])

		// Each data value must be a string (JSON-encoded), not an object.
		for k, v := range patch.Data {
			str, ok := v.(string)
			if !ok {
				t.Errorf("data[%q] is %T, want string (JSON-encoded); patch would fail with 'cannot unmarshal object'", k, v)
				continue
			}
			// The string should be valid JSON containing keyHash and metadata.group.
			var entry struct {
				KeyHash  string `json:"keyHash"`
				Metadata struct {
					Group string `json:"group"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal([]byte(str), &entry); err != nil {
				t.Errorf("data[%q] is not valid JSON: %v", k, err)
				continue
			}
			// keyHash must be sha256:<64 lowercase hex>
			if !strings.HasPrefix(entry.KeyHash, "sha256:") {
				t.Errorf("data[%q].keyHash = %q, want sha256:... prefix", k, entry.KeyHash)
			} else {
				hashPart := strings.TrimPrefix(entry.KeyHash, "sha256:")
				if len(hashPart) != 64 || !isHex(hashPart) {
					t.Errorf("data[%q].keyHash = %q, want sha256:<64 lowercase hex>", k, entry.KeyHash)
				}
			}
			// Verify the hash matches sha256(generated key).
			if entry.KeyHash != expectedHash {
				t.Errorf("data[%q].keyHash = %q, want %q (sha256 of generated key)",
					k, entry.KeyHash, expectedHash)
			}
			// group must be the AGENT's namespace, not the run namespace.
			if entry.Metadata.Group != "payments" {
				t.Errorf("data[%q].metadata.group = %q, want %q (agent namespace)", k, entry.Metadata.Group, "payments")
			}
		}
	})

	// T16. HTTPRoute is read from the run namespace.
	t.Run("httproute read from run namespace", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-payments"))
		_, _ = runScript("--context", "test-ctx", "--namespace", "payments", "--agent", "echo")
		calls := readLogCalls()
		routeCall := findCallWith(calls, "httproute")
		if routeCall == nil {
			t.Fatal("no httproute read in kubectl log")
		}
		gotNS := getArgValue(routeCall, "-n")
		if gotNS != "assayd-run-payments" {
			t.Errorf("httproute -n = %q, want assayd-run-payments", gotNS)
		}
	})

	// T17. The curl Host header uses the hostname from the HTTPRoute.
	t.Run("curl uses hostname from httproute", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-testns"))
		out, _ := runScript("--context", "test-ctx", "--namespace", "testns", "--agent", "echo")
		// The fake kubectl returns knownHostname for httproute.
		if !strings.Contains(out, fmt.Sprintf("Host: %s", knownHostname)) {
			t.Errorf("curl does not use hostname from HTTPRoute; output:\n%s\nwant Host: %s", out, knownHostname)
		}
	})

	// T18. All ConfigMap operations target the run namespace.
	t.Run("configmap operations target run namespace", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-payments"))
		_, _ = runScript("--context", "test-ctx", "--namespace", "payments", "--agent", "echo")
		calls := readLogCalls()
		for _, call := range calls {
			joined := strings.Join(call, " ")
			if strings.Contains(joined, "configmap") {
				gotNS := getArgValue(call, "-n")
				if gotNS != "assayd-run-payments" {
					t.Errorf("configmap operation -n = %q, want assayd-run-payments: %v", gotNS, call)
				}
			}
		}
	})

	// T19. B5a: First invocation creates ConfigMap with label and data in one write.
	t.Run("first invocation creates with single write", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-default"))
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		calls := readLogCalls()
		// Must use create -f -, not create + label.
		createCall := findCallWith(calls, "create", "-f")
		if createCall == nil {
			t.Fatal("expected create -f call for single write")
		}
		// Must NOT have separate "kubectl label configmap" call.
		// findCallWith checks substrings, so we need to verify no call has
		// "label" as a separate argument (command verb), not just in a jsonpath.
		for _, call := range calls {
			for _, arg := range call {
				if arg == "label" {
					t.Errorf("should not have separate label call; create with label in one write: %v", call)
				}
			}
		}
		// Verify exactly one create call (not two).
		createCount := 0
		for _, call := range calls {
			if findCallWith([][]string{call}, "create") != nil {
				createCount++
			}
		}
		if createCount != 1 {
			t.Errorf("expected 1 create call, got %d", createCount)
		}
	})

	// T20. B5b: Refuse existing ConfigMap without label.
	t.Run("refuses existing map without label", func(t *testing.T) {
		writeFakeKubectl(makeOpts(true, "", "assayd-run-default")) // exists but no label
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("expected script to fail when ConfigMap lacks label")
		}
		if !strings.Contains(out, "lacks") && !strings.Contains(out, "label") {
			t.Errorf("error should mention missing label; got:\n%s", out)
		}
	})

	// T21. B5c: Long namespace name uses discovered run namespace.
	t.Run("long namespace uses discovered run namespace", func(t *testing.T) {
		// A namespace longer than 63 - len("assayd-run-") = 52 chars is hashed.
		longNS := "this-is-a-very-long-namespace-name-that-exceeds-the-dns-limit"
		// The operator hashes it; simulate the discovered name.
		hashedRunNS := "assayd-run-this-is-a-very-long-namespace-name-th-abc123def456"
		writeFakeKubectl(makeOpts(false, "", hashedRunNS))
		out, err := runScript("--context", "test-ctx", "--namespace", longNS, "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		calls := readLogCalls()
		// The ConfigMap operation must target the hashed run namespace.
		for _, call := range calls {
			joined := strings.Join(call, " ")
			if strings.Contains(joined, "configmap") || strings.Contains(joined, "httproute") {
				gotNS := getArgValue(call, "-n")
				if gotNS != hashedRunNS {
					t.Errorf("operation -n = %q, want %q: %v", gotNS, hashedRunNS, call)
				}
			}
		}
	})

	// T22. B5d: Revoke command removes only the entry, not the whole map.
	t.Run("revoke command removes only entry", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-default"))
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		// Must NOT say "delete configmap"
		if strings.Contains(out, "delete configmap") {
			t.Error("revoke should not delete the whole configmap")
		}
		// Must use JSON patch to remove the entry.
		if !strings.Contains(out, "patch configmap") || !strings.Contains(out, "remove") {
			t.Errorf("revoke should use JSON patch to remove entry; got:\n%s", out)
		}
	})

	// T23. B5b: Preserves existing key when patching.
	t.Run("preserves existing key", func(t *testing.T) {
		writeFakeKubectl(makeOpts(true, "true", "assayd-run-default")) // exists with label
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		// Verify it uses patch, not create/apply.
		calls := readLogCalls()
		patchCall := findCallWith(calls, "patch", "configmap")
		if patchCall == nil {
			t.Fatal("expected patch call for existing ConfigMap")
		}
		// Patch should use merge, which preserves existing keys.
		if !strings.Contains(strings.Join(patchCall, " "), "merge") {
			t.Error("patch should use --type merge to preserve existing keys")
		}
	})

	// T24. Zero-match namespace discovery fails with diagnostic.
	t.Run("zero match namespace discovery fails", func(t *testing.T) {
		// No namespaces returned by label selector.
		writeFakeKubectl(makeOpts(false, "")) // no runNamespaces = empty list
		out, err := runScript("--context", "test-ctx", "--namespace", "orphan", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when no run namespace found")
		}
		// Script says "no run namespace found" (not "NotFound" which is kubectl's message).
		if !strings.Contains(out, "no run namespace") && !strings.Contains(out, "not found") {
			t.Errorf("error should mention namespace not found; got:\n%s", out)
		}
	})

	// T25. Two-match namespace discovery fails with diagnostic.
	t.Run("two match namespace discovery fails", func(t *testing.T) {
		// Two namespaces returned (ambiguous).
		writeFakeKubectl(makeOpts(false, "", "assayd-run-ns1", "assayd-run-ns2"))
		out, err := runScript("--context", "test-ctx", "--namespace", "ambiguous", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when multiple run namespaces found")
		}
		if !strings.Contains(out, "multiple") && !strings.Contains(out, "ambiguous") {
			t.Errorf("error should mention multiple namespaces; got:\n%s", out)
		}
	})

	// T26. Forbidden on namespace discovery surfaces the real error.
	t.Run("forbidden namespace discovery shows error", func(t *testing.T) {
		opts := makeOpts(false, "")
		opts.nsDiscoveryError = "Error from server (Forbidden): namespaces is forbidden"
		writeFakeKubectl(opts)
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when namespace discovery is forbidden")
		}
		if !strings.Contains(out, "Forbidden") {
			t.Errorf("error should surface Forbidden; got:\n%s", out)
		}
	})

	// T27. Label value "false" is treated as label-absent.
	t.Run("label value false treated as absent", func(t *testing.T) {
		writeFakeKubectl(makeOpts(true, "false", "assayd-run-default"))
		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when label value is 'false'")
		}
		if !strings.Contains(out, "lacks") && !strings.Contains(out, "label") {
			t.Errorf("error should mention missing label; got:\n%s", out)
		}
	})

	// T28. AlreadyExists on create falls through to patch path.
	// This simulates a race condition: the initial get returns NotFound,
	// but create fails with AlreadyExists because another invocation created
	// the ConfigMap between our read and write. Uses the unified stub.
	// Kills M19 (AlreadyExists reread: treat failed GET as missing label) and skipped reread.
	t.Run("already exists falls through to patch", func(t *testing.T) {
		// Configure unified stub: ConfigMap does not exist initially, create returns AlreadyExists.
		// After AlreadyExists, the stub auto-updates state so reread returns exists with label.
		opts := fakeKubectlOpts{
			configMapExists:     false,  // Initial state: NotFound
			labelValue:          "true", // Label value for reread
			runNamespaces:       []string{"assayd-run-default"},
			createAlreadyExists: true, // Create fails with AlreadyExists
		}
		writeFakeKubectl(opts)

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script should succeed via patch path: %v\n%s", err, out)
		}

		calls := readLogCalls()

		// Assert ORDERED trace: GET → create(AlreadyExists) → GET → patch
		// This kills the skipped-reread mutation.
		var trace []string
		for _, call := range calls {
			joined := strings.Join(call, " ")
			if strings.Contains(joined, "get configmap") {
				trace = append(trace, "GET")
			} else if strings.Contains(joined, "create") && strings.Contains(joined, "-f") {
				trace = append(trace, "CREATE")
			} else if strings.Contains(joined, "patch configmap") {
				trace = append(trace, "PATCH")
			}
		}
		expectedTrace := []string{"GET", "CREATE", "GET", "PATCH"}
		if len(trace) != len(expectedTrace) {
			t.Errorf("ordered trace: got %v, want %v", trace, expectedTrace)
		} else {
			for i := range trace {
				if trace[i] != expectedTrace[i] {
					t.Errorf("ordered trace[%d]: got %s, want %s", i, trace[i], expectedTrace[i])
				}
			}
		}

		// Verify the patch adds the key (preserves prior data).
		patchPayload := readPatch()
		if patchPayload == "" {
			t.Fatal("no patch payload")
		}
		var patch struct {
			Data map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal([]byte(patchPayload), &patch); err != nil {
			t.Fatalf("decode patch: %v", err)
		}
		if len(patch.Data) != 1 {
			t.Errorf("patch should add exactly one key; got %d", len(patch.Data))
		}
	})

	// T28b. Forbidden on reread (after AlreadyExists) fails with diagnostic, no patch sent.
	// This kills M19 (treat failed GET as missing label instead of error).
	t.Run("already exists forbidden reread fails with diagnostic", func(t *testing.T) {
		// Configure: create returns AlreadyExists, then reread returns Forbidden.
		opts := fakeKubectlOpts{
			configMapExists:           false, // Initial: NotFound
			runNamespaces:             []string{"assayd-run-default"},
			createAlreadyExists:       true, // Create fails with AlreadyExists
			alreadyExistsGetForbidden: true, // Reread after AlreadyExists returns Forbidden
		}
		writeFakeKubectl(opts)

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when reread after AlreadyExists returns Forbidden")
		}

		// Error should mention Forbidden or "could not read".
		if !strings.Contains(out, "Forbidden") && !strings.Contains(out, "could not read") {
			t.Errorf("error should mention Forbidden or read error; got:\n%s", out)
		}

		calls := readLogCalls()

		// Should NOT have patch (failed before patch).
		patchCall := findCallWith(calls, "patch", "configmap")
		if patchCall != nil {
			t.Error("no patch should be sent when reread fails with Forbidden")
		}
	})

	// T29. Revoke command quoting: execute the printed revoke lines UNCHANGED
	// (no repair of continuations), and compare the decoded JSON patch's path
	// to the exact entry created. Kills wrong revoke entry and missing continuation.
	t.Run("revoke command quotes arguments", func(t *testing.T) {
		// Context with a space to test quoting.
		contextWithSpace := "review context"
		writeFakeKubectl(makeOpts(false, "", "assayd-run-default"))
		out, err := runScript("--context", contextWithSpace, "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}

		// Extract the printed revoke command lines UNCHANGED (including continuations).
		// The command spans two lines starting with "  kubectl". Pass them to bash
		// exactly as printed - bash handles the backslash-continuation.
		lines := strings.Split(out, "\n")
		var revokeLines []string
		for i, line := range lines {
			if strings.Contains(line, "To revoke this key") {
				// Collect all subsequent lines starting with "  " (the indented command)
				for j := i + 1; j < len(lines) && (strings.HasPrefix(lines[j], "  ") || strings.TrimSpace(lines[j]) == ""); j++ {
					if strings.TrimSpace(lines[j]) != "" {
						revokeLines = append(revokeLines, lines[j])
					}
				}
				break
			}
		}
		if len(revokeLines) == 0 {
			t.Fatalf("could not find revoke command in output:\n%s", out)
		}
		// Join with newlines exactly as printed - bash handles continuation
		revokeCmd := strings.Join(revokeLines, "\n")

		// Get the keyHash from the create call stdin (YAML, not JSON).
		// The YAML has lines like: '  "key-<hash>": "{...}"'
		// Extract the key name from the YAML data section.
		createData, _ := os.ReadFile(stateFile + ".create")
		var createdKeyHash string
		for _, line := range strings.Split(string(createData), "\n") {
			line = strings.TrimSpace(line)
			// Handle quoted key: "key-<hash>": "..."
			if strings.HasPrefix(line, `"key-`) {
				// Extract the key name from between quotes
				parts := strings.SplitN(line, `":`, 2)
				if len(parts) >= 1 {
					createdKeyHash = strings.TrimPrefix(parts[0], `"`)
				}
				break
			}
			// Also handle unquoted key: key-<hash>: "..."
			if strings.HasPrefix(line, "key-") && strings.Contains(line, ":") {
				parts := strings.SplitN(line, ":", 2)
				createdKeyHash = strings.TrimSpace(parts[0])
				break
			}
		}
		if createdKeyHash == "" {
			t.Fatalf("could not determine created key hash from create stdin:\n%s", string(createData))
		}

		// Clear log and execute the revoke command.
		if err := os.WriteFile(logFile, nil, 0644); err != nil {
			t.Fatal(err)
		}
		// Reset state: ConfigMap exists for revoke.
		state := kubectlState{
			ConfigMapExists: true,
			LabelValue:      "true",
			RunNamespaces:   []string{"assayd-run-default"},
			KnownHostname:   knownHostname,
		}
		writeKubectlState(t, stateFile, state)

		// Execute the revoke command UNCHANGED through bash.
		// This kills the missing-continuation mutation: if continuation is broken,
		// bash will error.
		cmd := exec.Command("bash", "-c", revokeCmd)
		cmd.Env = append(os.Environ(), "PATH="+tempDir+":"+os.Getenv("PATH"))
		revokeOut, revokeErr := cmd.CombinedOutput()
		if revokeErr != nil {
			t.Fatalf("revoke command failed (broken continuation?): %v\n%s\ncommand:\n%s", revokeErr, revokeOut, revokeCmd)
		}

		// Verify the revoke command's argv.
		revokeCalls := readLogCalls()
		if len(revokeCalls) == 0 {
			t.Fatal("no kubectl calls from revoke command")
		}
		revokeCall := revokeCalls[0]

		// Assert exact context value (with space preserved, not split).
		gotContext := getArgValue(revokeCall, "--context")
		if gotContext != contextWithSpace {
			t.Errorf("revoke --context = %q, want %q", gotContext, contextWithSpace)
		}

		// Assert exact namespace.
		gotNS := getArgValue(revokeCall, "-n")
		if gotNS != "assayd-run-default" {
			t.Errorf("revoke -n = %q, want assayd-run-default", gotNS)
		}

		// Assert patch type is --type=json (not --type=merge which must FAIL)
		gotType := getArgValue(revokeCall, "--type")
		if gotType != "json" {
			t.Errorf("revoke --type = %q, want json (--type=merge must FAIL)", gotType)
		}

		// Extract and decode the JSON patch to verify it removes the exact entry created.
		patchArg := ""
		for i, arg := range revokeCall {
			if arg == "-p" && i+1 < len(revokeCall) {
				patchArg = revokeCall[i+1]
				break
			}
		}
		if patchArg == "" {
			t.Fatal("revoke command has no -p argument")
		}

		// Decode the JSON patch and verify the path matches the created entry.
		// This kills the wrong-revoke-entry mutation.
		var patch []struct {
			Op   string `json:"op"`
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(patchArg), &patch); err != nil {
			t.Fatalf("decode revoke patch: %v; patch: %s", err, patchArg)
		}
		if len(patch) != 1 {
			t.Errorf("revoke patch should have exactly 1 operation; got %d", len(patch))
		}
		if patch[0].Op != "remove" {
			t.Errorf("revoke patch op = %q, want remove", patch[0].Op)
		}
		// Verify the path is /data/<createdKeyHash>
		expectedPath := "/data/" + createdKeyHash
		if patch[0].Path != expectedPath {
			t.Errorf("revoke patch path = %q, want %q (exact entry created)", patch[0].Path, expectedPath)
		}
	})

	// T30. Forbidden on ConfigMap GET fails with real error and no writes.
	t.Run("forbidden configmap get fails with error", func(t *testing.T) {
		opts := fakeKubectlOpts{
			configMapExists: true, // We want the GET to happen
			labelValue:      "true",
			runNamespaces:   []string{"assayd-run-default"},
			cmGetForbidden:  true, // GET returns Forbidden
		}
		writeFakeKubectl(opts)

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail when ConfigMap GET is Forbidden")
		}
		// Error should surface "Forbidden".
		if !strings.Contains(out, "Forbidden") {
			t.Errorf("error should mention Forbidden; got:\n%s", out)
		}

		// No writes should have occurred.
		state := readKubectlState(t, stateFile)
		if state.WriteCount != 0 {
			t.Errorf("Forbidden GET should result in no writes; got %d", state.WriteCount)
		}
	})

	// T31. Create sends correct namespace and data.
	t.Run("create has correct namespace and data", func(t *testing.T) {
		writeFakeKubectl(makeOpts(false, "", "assayd-run-payments"))
		out, err := runScript("--context", "test-ctx", "--namespace", "payments", "--agent", "echo")
		if err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}

		// Find the create call.
		calls := readLogCalls()
		createCall := findCallWith(calls, "create", "-f")
		if createCall == nil {
			t.Fatal("no create call")
		}

		// Assert namespace is the RUN namespace, not the agent namespace.
		gotNS := getArgValue(createCall, "-n")
		if gotNS != "assayd-run-payments" {
			t.Errorf("create -n = %q, want assayd-run-payments", gotNS)
		}

		// Verify the create stdin contains the data with keyHash.
		createData, err := os.ReadFile(createFile)
		if err != nil {
			t.Fatalf("read create stdin: %v", err)
		}
		if !strings.Contains(string(createData), "keyHash") {
			t.Errorf("create data should contain keyHash; got:\n%s", createData)
		}
		// Verify the data has metadata.group = agent namespace (not run namespace).
		// The JSON is double-escaped in YAML, so look for the escaped form.
		if !strings.Contains(string(createData), `\"group\":`) && !strings.Contains(string(createData), `"group":`) {
			t.Errorf("create data should contain metadata.group; got:\n%s", createData)
		}
	})

	// T32. Warning on stderr during success does not corrupt output.
	// This pins stderr separation (kills M18: merge stderr in ConfigMap read).
	t.Run("warning on success does not corrupt output", func(t *testing.T) {
		// ConfigMap exists with label "true", but GET emits a warning on stderr.
		opts := fakeKubectlOpts{
			configMapExists: true,
			labelValue:      "true",
			runNamespaces:   []string{"assayd-run-default"},
			stderrWarning:   "Warning: resource version conflict",
		}
		writeFakeKubectl(opts)

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script should succeed despite warning: %v\n%s", err, out)
		}

		// Output should contain the success message (API Key).
		if !strings.Contains(out, "API Key") {
			t.Errorf("output should contain 'API Key'; got:\n%s", out)
		}

		// Output should NOT be corrupted by the warning.
		// If stderr were merged with stdout, the "true" label value would be
		// concatenated with the warning, corrupting the check.
		if strings.Contains(out, "Warning") {
			t.Errorf("warning should not appear in stdout (stderr must be separated); got:\n%s", out)
		}

		// Should have succeeded with a patch (existing CM with label).
		calls := readLogCalls()
		patchCall := findCallWith(calls, "patch", "configmap")
		if patchCall == nil {
			t.Error("expected patch call for existing CM")
		}
	})
}

// TestMutationAgentNameRequired verifies that both manifests set AGENT_NAME.
// This is not a source-text check: the behavioural test
// TestResponderBehaviorMatchesManifests exercises the value at runtime.
func TestMutationAgentNameRequired(t *testing.T) {
	for _, name := range []string{"echo-agent.yaml", "bad-revision.yaml"} {
		a := decodeAgent(t, name)
		var hasAgentName bool
		for _, e := range a.Spec.Runtime.Env {
			if e.Name == "AGENT_NAME" && e.Value == a.Name {
				hasAgentName = true
				break
			}
		}
		if !hasAgentName {
			t.Errorf("%s: AGENT_NAME env must be set to %q", name, a.Name)
		}
	}
}

// T18. The bad-revision.yaml has ANSWER_PREFIX that causes failure.
func TestBadRevisionHasAnswerPrefix(t *testing.T) {
	bad := decodeAgent(t, "bad-revision.yaml")
	var hasPrefix bool
	for _, e := range bad.Spec.Runtime.Env {
		if e.Name == "ANSWER_PREFIX" && e.Value != "" && e.Value != "echo: " {
			hasPrefix = true
			break
		}
	}
	if !hasPrefix {
		t.Error("bad-revision.yaml must have ANSWER_PREFIX set to something other than 'echo: '")
	}
}

// TestScriptChecksDependencies is a behavioural test that verifies the dependency
// check runs before any kubectl call. It is not a source-text mutation test.
// This is a BEHAVIORAL test: run the script with each tool missing and verify
// it fails with a clear error and no kubectl calls.
func TestScriptChecksDependencies(t *testing.T) {
	scriptPath := filepath.Join(examplesDir(t), "api-key.sh")

	// Resolve bash path in this process (before we build an isolated PATH).
	// This is portable across macOS and Ubuntu where /bin may be a symlink.
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	// For each required tool, run with it missing and verify the script fails.
	for _, missingTool := range []string{"kubectl", "openssl", "jq"} {
		t.Run("missing_"+missingTool, func(t *testing.T) {
			tempDir := t.TempDir()
			logFile := filepath.Join(tempDir, "kubectl.log")

			// Create fake versions of all tools EXCEPT the missing one.
			// These fakes are standalone and do NOT call the real binaries,
			// so if the dependency check is removed, the script will still
			// fail when it can't find the missing tool.
			for _, tool := range []string{"kubectl", "openssl", "jq"} {
				if tool == missingTool {
					continue
				}
				fakePath := filepath.Join(tempDir, tool)
				var script string
				switch tool {
				case "kubectl":
					script = fmt.Sprintf(`#!/bin/bash
echo "$@" >> %q
exit 0
`, logFile)
				case "openssl":
					// Standalone fake that returns predictable values.
					script = `#!/bin/bash
if [[ "$1" == "rand" ]]; then
  echo "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"
  exit 0
fi
if [[ "$1" == "dgst" ]]; then
  # Return a fixed hash (doesn't need to be correct for this test).
  echo "SHA2-256(stdin)= d6468a4a3b1987b2675ef2112ad8b77b1b2a21afaa53efd5019973eab31a0b6c"
  exit 0
fi
exit 0
`
				case "jq":
					// Standalone fake that JSON-encodes input.
					script = `#!/bin/bash
read -r input
escaped=$(echo "$input" | sed 's/\\/\\\\/g; s/"/\\"/g')
printf '"%s"' "$escaped"
`
				}
				if err := os.WriteFile(fakePath, []byte(script), 0755); err != nil {
					t.Fatalf("write fake %s: %v", tool, err)
				}
			}

			// Create symlinks for system utilities the script needs.
			// Use exec.LookPath to find them portably (works on macOS and Ubuntu
			// where /bin may be a symlink to /usr/bin).
			for _, util := range []string{"sed", "cat", "awk"} {
				realPath, err := exec.LookPath(util)
				if err != nil {
					t.Fatalf("%s not found: %v", util, err)
				}
				if err := os.Symlink(realPath, filepath.Join(tempDir, util)); err != nil && !os.IsExist(err) {
					t.Fatalf("symlink %s: %v", util, err)
				}
			}

			// Run with PATH containing ONLY tempDir. Launch bash by absolute path
			// (resolved above) so it doesn't need to be in PATH.
			cmd := exec.Command(bashPath, scriptPath,
				"--context", "test-ctx", "--namespace", "default", "--agent", "echo")
			cmd.Env = []string{"PATH=" + tempDir}
			out, err := cmd.CombinedOutput()

			// Must fail.
			if err == nil {
				t.Errorf("script should fail when %s is missing, but succeeded", missingTool)
			}

			// Error message must be from the dependency check, not a later failure.
			// The check prints: "error: <tool> is required but not found in PATH."
			expectedMsg := fmt.Sprintf("%s is required but not found", missingTool)
			if !strings.Contains(string(out), expectedMsg) {
				t.Errorf("error message should be from dependency check; got:\n%s\nwant substring: %q",
					out, expectedMsg)
			}

			// No kubectl calls should have been made (dependency check runs BEFORE any kubectl).
			if logData, _ := os.ReadFile(logFile); len(logData) > 0 {
				t.Errorf("kubectl was called despite missing %s: %s", missingTool, logData)
			}
		})
	}
}

// TestJqFailurePreventsWrite verifies that if jq fails (exits non-zero),
// the script exits non-zero without writing to the ConfigMap and without
// printing a key. This kills the mutation where jq is called in a heredoc
// (command substitution ignores failures).
func TestJqFailurePreventsWrite(t *testing.T) {
	scriptPath := filepath.Join(examplesDir(t), "api-key.sh")

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}

	tempDir := t.TempDir()
	logFile := filepath.Join(tempDir, "kubectl.log")

	// Create a fake jq that FAILS (exit 1)
	fakeJq := filepath.Join(tempDir, "jq")
	jqScript := `#!/bin/bash
echo "jq: simulated failure" >&2
exit 1
`
	if err := os.WriteFile(fakeJq, []byte(jqScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Create fake kubectl that logs calls
	fakeKubectl := filepath.Join(tempDir, "kubectl")
	kubectlScript := fmt.Sprintf(`#!/bin/bash
echo "$@" >> %q
# Return success for namespace discovery
if [[ "$*" == *"get namespace"* ]]; then
  echo "assayd-run-default"
  exit 0
fi
# Return NotFound for ConfigMap get (triggers create path)
if [[ "$*" == *"get configmap"* ]]; then
  echo "Error from server (NotFound)" >&2
  exit 1
fi
exit 0
`, logFile)
	if err := os.WriteFile(fakeKubectl, []byte(kubectlScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Create fake openssl
	fakeOpenssl := filepath.Join(tempDir, "openssl")
	opensslScript := `#!/bin/bash
if [[ "$1" == "rand" ]]; then
  echo "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"
  exit 0
fi
if [[ "$1" == "dgst" ]]; then
  # Read the key as the real one does: without it the script's own echo can
  # hit a closed pipe, and pipefail ends the script before it reaches jq.
  cat >/dev/null
  echo "SHA2-256(stdin)= d6468a4a3b1987b2675ef2112ad8b77b1b2a21afaa53efd5019973eab31a0b6c"
  exit 0
fi
exit 0
`
	if err := os.WriteFile(fakeOpenssl, []byte(opensslScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Symlink utilities
	for _, util := range []string{"sed", "cat", "awk", "grep", "mktemp", "rm", "printf", "echo", "tr"} {
		realPath, _ := exec.LookPath(util)
		if realPath != "" {
			_ = os.Symlink(realPath, filepath.Join(tempDir, util))
		}
	}

	_ = os.WriteFile(logFile, nil, 0644)

	cmd := exec.Command(bashPath, scriptPath,
		"--context", "test-ctx", "--namespace", "default", "--agent", "echo")
	cmd.Env = []string{"PATH=" + tempDir}
	out, runErr := cmd.CombinedOutput()

	// Script must fail
	if runErr == nil {
		t.Error("script should fail when jq fails, but succeeded")
	}

	// Error message should mention jq or encoding
	if !strings.Contains(string(out), "jq") && !strings.Contains(string(out), "encode") {
		t.Errorf("error should mention jq failure (run error: %v; process: %v; exit code: %d); got:\n%s",
			runErr, cmd.ProcessState, cmd.ProcessState.ExitCode(), out)
	}

	// No create or patch should have run
	logData, _ := os.ReadFile(logFile)
	if strings.Contains(string(logData), "create") {
		t.Errorf("kubectl create was called despite jq failure: %s", logData)
	}
	if strings.Contains(string(logData), "patch") {
		t.Errorf("kubectl patch was called despite jq failure: %s", logData)
	}

	// Neither the banner nor the key itself may appear anywhere in the output.
	const stubKey = "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"
	if strings.Contains(string(out), "API Key") || strings.Contains(string(out), stubKey) {
		t.Errorf("key was printed despite jq failure; output:\n%s", out)
	}
}

// NOTE: TestMutationChangingDefaultPrefix, TestScriptRequiresContextInCode,
// TestScriptUsesRunNamespace, and TestMutationRemoveContextGuard were removed
// per issue #237 (B5): these source-text mutation tests grep the script where
// behavioural tests exist (TestAPIKeyScriptBehavior subtests T12 "refuses
// without context", T19-23) and cannot fail independently.
