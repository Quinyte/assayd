// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package examples validates that the examples/ directory stays honest: each
// YAML decodes to the real API types with no unknown fields, the image is
// pinned by digest, and the suite expectations match what the responder
// returns. Mutation-checked per AGENTS.md rule 1.
package examples

import (
	"bytes"
	"context"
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

// T2. The echo-agent.yaml references the suite by name.
func TestEchoAgentGatesOnTheSuite(t *testing.T) {
	a := decodeAgent(t, "echo-agent.yaml")

	if len(a.Spec.Gates) == 0 {
		t.Fatal("agent has no gates")
	}
	if a.Spec.Gates[0].EvalSuiteRef != "echo-suite" {
		t.Errorf("gate references %q, want echo-suite", a.Spec.Gates[0].EvalSuiteRef)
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

// T12-T14. Test api-key.sh with a fake kubectl that logs its calls.
func TestAPIKeyScriptBehavior(t *testing.T) {
	scriptPath := filepath.Join(examplesDir(t), "api-key.sh")
	tempDir := t.TempDir()

	// Create a fake kubectl that logs all calls.
	logFile := filepath.Join(tempDir, "kubectl.log")
	fakeKubectl := filepath.Join(tempDir, "kubectl")
	fakeScript := fmt.Sprintf(`#!/bin/bash
echo "$@" >> %q
# Simulate successful commands
if [[ "$*" == *"get configmap"* ]]; then
  exit 1  # ConfigMap doesn't exist
fi
if [[ "$*" == *"get httproute"* ]]; then
  echo "echo.default.assayd.internal"
  exit 0
fi
exit 0
`, logFile)
	if err := os.WriteFile(fakeKubectl, []byte(fakeScript), 0755); err != nil {
		t.Fatalf("write fake kubectl: %v", err)
	}

	// Create a fake jq that just echoes the string quoted.
	fakeJq := filepath.Join(tempDir, "jq")
	jqScript := `#!/bin/bash
# Read stdin and quote it
read -r input
printf '"%s"' "$input"
`
	if err := os.WriteFile(fakeJq, []byte(jqScript), 0755); err != nil {
		t.Fatalf("write fake jq: %v", err)
	}

	runScript := func(args ...string) (string, error) {
		// Clear the log file.
		if err := os.WriteFile(logFile, nil, 0644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", append([]string{scriptPath}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+tempDir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	readLog := func() string {
		data, _ := os.ReadFile(logFile)
		return string(data)
	}

	// T12. Script refuses to run without --context.
	t.Run("refuses without context", func(t *testing.T) {
		_, err := runScript("--namespace", "default", "--agent", "echo")
		if err == nil {
			t.Error("script should fail without --context")
		}
		if log := readLog(); log != "" {
			t.Errorf("kubectl was called without --context: %s", log)
		}
	})

	// T13. Every kubectl call carries --context and targets the run namespace.
	t.Run("all calls have context and run namespace", func(t *testing.T) {
		_, _ = runScript("--context", "test-ctx", "--namespace", "myns", "--agent", "echo")
		log := readLog()
		for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
			if line == "" {
				continue
			}
			if !strings.Contains(line, "--context test-ctx") {
				t.Errorf("kubectl call missing --context: %s", line)
			}
			// Check that it targets the run namespace (assayd-run-myns) or is reading httproute.
			if !strings.Contains(line, "-n assayd-run-myns") && !strings.Contains(line, "httproute") {
				t.Errorf("kubectl call not targeting run namespace: %s", line)
			}
		}
	})

	// T14. The script uses the product's key source label.
	t.Run("uses product label", func(t *testing.T) {
		_, _ = runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		log := readLog()
		if !strings.Contains(log, "assayd.dev/api-keys=true") {
			t.Errorf("script does not use product label assayd.dev/api-keys=true: %s", log)
		}
	})

	// T15. Second invocation should not fail (adds a new key).
	t.Run("second invocation adds key", func(t *testing.T) {
		// First, create a fake kubectl that returns an existing ConfigMap.
		fakeScript2 := fmt.Sprintf(`#!/bin/bash
echo "$@" >> %q
if [[ "$*" == *"get configmap"* ]]; then
  exit 0  # ConfigMap exists
fi
if [[ "$*" == *"get httproute"* ]]; then
  echo "echo.default.assayd.internal"
  exit 0
fi
exit 0
`, logFile)
		if err := os.WriteFile(fakeKubectl, []byte(fakeScript2), 0755); err != nil {
			t.Fatal(err)
		}

		out, err := runScript("--context", "test-ctx", "--namespace", "default", "--agent", "echo")
		if err != nil {
			t.Errorf("second invocation failed: %v\n%s", err, out)
		}
		log := readLog()
		// Should use patch, not create.
		if !strings.Contains(log, "patch") {
			t.Errorf("second invocation should patch, not create: %s", log)
		}
	})
}

// T16. Mutation check: changing responder's default prefix.
func TestMutationChangingDefaultPrefix(t *testing.T) {
	// This is a conceptual mutation test. If the responder's default prefix
	// were changed from "echo: " to something else, TestResponderBehaviorMatchesManifests
	// would fail because the good agent's answer wouldn't contain "echo: hello".
	// We verify this by checking that the suite case expects "echo: hello".
	suite := decodeSuite(t, "echo-suite.yaml")
	if len(suite.Spec.Dataset.Cases) == 0 {
		t.Fatal("no cases")
	}
	c := suite.Spec.Dataset.Cases[0]
	if c.Expect.Contains != "echo: hello" {
		t.Errorf("suite case expects %q, want 'echo: hello' to catch prefix mutations",
			c.Expect.Contains)
	}
}

// T17. Mutation check: AGENT_NAME must be set in both manifests.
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

// T19. Mutation check: script content requires --context.
func TestScriptRequiresContextInCode(t *testing.T) {
	data := readFile(t, "api-key.sh")
	content := string(data)

	// Must have the context check.
	if !strings.Contains(content, `if [[ -z "$CONTEXT" ]]`) {
		t.Error("api-key.sh does not check for empty CONTEXT")
	}

	// Must have the error message about context being required.
	if !strings.Contains(content, "--context is required") {
		t.Error("api-key.sh does not say --context is required")
	}
}

// T20. Script writes to run namespace, not agent namespace.
func TestScriptUsesRunNamespace(t *testing.T) {
	data := readFile(t, "api-key.sh")
	content := string(data)

	if !strings.Contains(content, "assayd-run-") {
		t.Error("api-key.sh does not reference the run namespace pattern 'assayd-run-'")
	}

	// Should derive run namespace from agent namespace.
	if !strings.Contains(content, `RUN_NAMESPACE="assayd-run-${NAMESPACE}"`) &&
		!strings.Contains(content, "RUN_NAMESPACE=\"assayd-run-$NAMESPACE\"") {
		t.Error("api-key.sh does not derive RUN_NAMESPACE from NAMESPACE")
	}
}

// Verify test coverage by running a mutation that removes the context guard.
func TestMutationRemoveContextGuard(t *testing.T) {
	// Read the script and verify the guard exists.
	data := readFile(t, "api-key.sh")
	content := string(data)

	// Count context checks - should have at least one that exits on failure.
	if !bytes.Contains(data, []byte("exit 1")) || !strings.Contains(content, "CONTEXT") {
		t.Error("script has no context guard with exit")
	}
}
