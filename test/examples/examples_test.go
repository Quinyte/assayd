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

// T12-T20. Test api-key.sh with a fake kubectl that logs its calls.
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

	// Create a fake kubectl that logs all calls as JSON arrays and captures patch payload.
	logFile := filepath.Join(tempDir, "kubectl.log")
	patchFile := filepath.Join(tempDir, "patch.json")
	fakeKubectl := filepath.Join(tempDir, "kubectl")

	// configMapHasLabel controls whether the existing ConfigMap has the required label.
	// labelValue is the actual label value returned (use "true", "false", or empty).
	// nsDiscoveryError simulates Forbidden or other errors on namespace discovery.
	// createAlreadyExists simulates race condition where create fails with AlreadyExists.
	type fakeKubectlOpts struct {
		configMapExists    bool
		labelValue         string   // "true", "false", or ""
		runNamespaces      []string // for discovery; zero means NotFound behavior
		nsDiscoveryError   string   // "Forbidden", "" (success), etc.
		createAlreadyExists bool
	}

	writeFakeKubectl := func(opts fakeKubectlOpts) {
		// Join namespaces with space for output.
		nsOutput := strings.Join(opts.runNamespaces, " ")
		// Log each call as a JSON array of arguments for exact parsing.
		fakeScript := fmt.Sprintf(`#!/bin/bash
# Log argv as JSON array
printf '[' >> %q
first=1
for arg in "$@"; do
  if [[ $first -eq 0 ]]; then printf ',' >> %q; fi
  first=0
  # Escape quotes and backslashes in the argument
  escaped=$(printf '%%s' "$arg" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '"%%s"' "$escaped" >> %q
done
printf ']\n' >> %q

# Simulate successful commands
# B5c: get namespace with label selector for run namespace discovery
if [[ "$*" == *"get namespace"*"-l"* ]]; then
  if [[ -n %q ]]; then
    echo %q >&2
    exit 1
  fi
  echo %q
  exit 0
fi
if [[ "$*" == *"get configmap"* ]]; then
  if ! %s; then
    echo "Error from server (NotFound)" >&2
    exit 1  # ConfigMap doesn't exist
  fi
  # ConfigMap exists. If jsonpath requested, return the label value.
  if [[ "$*" == *"jsonpath"* ]]; then
    echo %q
  fi
  exit 0
fi
if [[ "$*" == *"get httproute"* ]]; then
  echo %q
  exit 0
fi
if [[ "$*" == *"patch configmap"* ]]; then
  # Extract and save the -p argument
  for ((i=1; i<=$#; i++)); do
    if [[ "${!i}" == "-p" ]]; then
      j=$((i+1))
      echo "${!j}" > %q
    fi
  done
  exit 0
fi
if [[ "$*" == *"create"*"-f"* ]]; then
  # Capture stdin for verification
  cat > %q.create
  if %s; then
    echo "Error from server (AlreadyExists)" >&2
    exit 1
  fi
  exit 0
fi
exit 0
`, logFile, logFile, logFile, logFile,
			opts.nsDiscoveryError, opts.nsDiscoveryError, nsOutput,
			fmt.Sprintf("%t", opts.configMapExists), opts.labelValue,
			knownHostname, patchFile, patchFile,
			fmt.Sprintf("%t", opts.createAlreadyExists))
		if err := os.WriteFile(fakeKubectl, []byte(fakeScript), 0755); err != nil {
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

	runScript := func(args ...string) (string, error) {
		// Clear the log and patch files.
		if err := os.WriteFile(logFile, nil, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(patchFile, nil, 0644); err != nil {
			t.Fatal(err)
		}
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
		createData, err := os.ReadFile(patchFile + ".create")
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
	// the ConfigMap between our read and write.
	t.Run("already exists falls through to patch", func(t *testing.T) {
		// Use a stateful kubectl that changes behavior based on call count.
		// State file tracks call sequence.
		stateFile := filepath.Join(tempDir, "state.json")
		_ = os.WriteFile(stateFile, []byte(`{"cm_exists":false,"create_called":false}`), 0644)

		// Stateful kubectl script:
		// 1. First "get configmap" -> NotFound
		// 2. "create -f -" -> AlreadyExists, sets cm_exists=true
		// 3. Second "get configmap" (re-read) -> exists with label "true"
		// 4. "patch configmap" -> success
		statefulScript := fmt.Sprintf(`#!/bin/bash
printf '[' >> %q
first=1
for arg in "$@"; do
  if [[ $first -eq 0 ]]; then printf ',' >> %q; fi
  first=0
  escaped=$(printf '%%s' "$arg" | sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '"%%s"' "$escaped" >> %q
done
printf ']\n' >> %q

# Read state
state=$(cat %q)
cm_exists=$(echo "$state" | grep -o '"cm_exists":true' || true)
create_called=$(echo "$state" | grep -o '"create_called":true' || true)

# Namespace discovery
if [[ "$*" == *"get namespace"*"-l"* ]]; then
  echo "assayd-run-default"
  exit 0
fi

# ConfigMap operations
if [[ "$*" == *"get configmap"* ]]; then
  if [[ -n "$cm_exists" ]]; then
    # ConfigMap exists now (after race)
    if [[ "$*" == *"jsonpath"* ]]; then
      echo "true"  # has the label
    fi
    exit 0
  else
    echo "Error from server (NotFound)" >&2
    exit 1
  fi
fi

if [[ "$*" == *"create"*"-f"* ]]; then
  cat > %q.create
  # First create -> AlreadyExists, update state
  echo '{"cm_exists":true,"create_called":true}' > %q
  echo "Error from server (AlreadyExists)" >&2
  exit 1
fi

if [[ "$*" == *"patch configmap"* ]]; then
  # Extract and save the -p argument
  for ((i=1; i<=$#; i++)); do
    if [[ "${!i}" == "-p" ]]; then
      j=$((i+1))
      echo "${!j}" > %q
    fi
  done
  exit 0
fi

if [[ "$*" == *"get httproute"* ]]; then
  echo %q
  exit 0
fi

exit 0
`, logFile, logFile, logFile, logFile, stateFile, patchFile, stateFile, patchFile, knownHostname)

		if err := os.WriteFile(fakeKubectl, []byte(statefulScript), 0755); err != nil {
			t.Fatal(err)
		}

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Fatalf("script should succeed via patch path: %v\n%s", err, out)
		}

		calls := readLogCalls()

		// Should have create call (which failed with AlreadyExists).
		createCall := findCallWith(calls, "create", "-f")
		if createCall == nil {
			t.Error("expected create call attempt")
		}

		// Should have patch call (the recovery path).
		patchCall := findCallWith(calls, "patch", "configmap")
		if patchCall == nil {
			t.Error("expected patch call after AlreadyExists")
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

// NOTE: TestMutationChangingDefaultPrefix, TestScriptRequiresContextInCode,
// TestScriptUsesRunNamespace, and TestMutationRemoveContextGuard were removed
// per issue #237 (B5): these source-text mutation tests grep the script where
// behavioural tests exist (TestAPIKeyScriptBehavior subtests T12 "refuses
// without context", T19-23) and cannot fail independently.
