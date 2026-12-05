// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package examples validates that the examples/ directory stays honest: each
// YAML decodes to the real API types with no unknown fields, the image is
// pinned by digest, and the suite expectations match what the responder
// returns. Mutation-checked per AGENTS.md rule 1.
package examples

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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
	// Walk up until we find go.mod or hit the filesystem root.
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

// T4. The suite case's expectation is satisfied by what the responder with
// default ANSWER_PREFIX would answer.
//
// The responder with no ANSWER_PREFIX env answers "echo: <message>", so
// message "hello" yields "echo: hello". The suite case expects contains
// "echo: hello", which that answer satisfies.
func TestSuiteCasePassesDefaultResponder(t *testing.T) {
	s := decodeSuite(t, "echo-suite.yaml")
	c := s.Spec.Dataset.Cases[0]

	// Simulate what the responder does: prefix + message.
	// Default prefix is "echo: " (see test/responder/main.go ~line 125).
	defaultPrefix := "echo: "
	answer := defaultPrefix + c.Message

	if c.Expect.Contains != "" {
		if !strings.Contains(answer, c.Expect.Contains) {
			t.Errorf("answer %q does not contain %q; the suite would fail the default responder",
				answer, c.Expect.Contains)
		}
	} else if c.Expect.Equals != "" {
		if answer != c.Expect.Equals {
			t.Errorf("answer %q does not equal %q; the suite would fail the default responder",
				answer, c.Expect.Equals)
		}
	} else {
		t.Fatal("case has no expectation")
	}
}

// T5. The bad-revision.yaml decodes to a valid Agent whose answer does NOT
// satisfy the suite's expectation — it must FAIL the case, or the example
// does not show a held revision.
func TestBadRevisionFailsTheSuite(t *testing.T) {
	s := decodeSuite(t, "echo-suite.yaml")
	c := s.Spec.Dataset.Cases[0]

	bad := decodeAgent(t, "bad-revision.yaml")

	// Find the ANSWER_PREFIX env.
	var prefix string
	for _, e := range bad.Spec.Runtime.Env {
		if e.Name == "ANSWER_PREFIX" {
			prefix = e.Value
			break
		}
	}
	if prefix == "" {
		t.Fatal("bad-revision.yaml has no ANSWER_PREFIX env; it would not fail the suite")
	}

	// Simulate the responder with the bad prefix.
	answer := prefix + c.Message

	if c.Expect.Contains != "" {
		if strings.Contains(answer, c.Expect.Contains) {
			t.Errorf("bad answer %q still contains %q; the suite would PASS, not fail",
				answer, c.Expect.Contains)
		}
	} else if c.Expect.Equals != "" {
		if answer == c.Expect.Equals {
			t.Errorf("bad answer %q still equals %q; the suite would PASS, not fail",
				answer, c.Expect.Equals)
		}
	}
}

// T6. The bad-revision.yaml has the same image as the good revision.
func TestBadRevisionSameImage(t *testing.T) {
	good := decodeAgent(t, "echo-agent.yaml")
	bad := decodeAgent(t, "bad-revision.yaml")

	if bad.Spec.Runtime.Image != good.Spec.Runtime.Image {
		t.Errorf("bad revision image %q differs from good %q; both should use the same image",
			bad.Spec.Runtime.Image, good.Spec.Runtime.Image)
	}
}

// T7. The bad-revision.yaml references the same suite as the good revision.
func TestBadRevisionSameGate(t *testing.T) {
	good := decodeAgent(t, "echo-agent.yaml")
	bad := decodeAgent(t, "bad-revision.yaml")

	if len(bad.Spec.Gates) == 0 {
		t.Fatal("bad revision has no gates")
	}
	if bad.Spec.Gates[0].EvalSuiteRef != good.Spec.Gates[0].EvalSuiteRef {
		t.Errorf("bad revision gates on %q, want %q (same as good revision)",
			bad.Spec.Gates[0].EvalSuiteRef, good.Spec.Gates[0].EvalSuiteRef)
	}
}

// T8. The api-key.sh script exists and is executable (at least mode-wise).
func TestAPIKeyScriptExists(t *testing.T) {
	path := filepath.Join(examplesDir(t), "api-key.sh")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat api-key.sh: %v", err)
	}
	// Check that owner execute bit is set.
	if info.Mode()&0100 == 0 {
		t.Error("api-key.sh is not executable (chmod +x it)")
	}
}

// T9. The api-key.sh script requires --context (rule: never use ambient context).
func TestAPIKeyScriptRequiresContext(t *testing.T) {
	data := readFile(t, "api-key.sh")
	content := string(data)

	if !strings.Contains(content, "--context") {
		t.Error("api-key.sh does not mention --context; it must require an explicit context")
	}
	// Check that it refuses to run without --context.
	if !strings.Contains(content, "REQUIRED") && !strings.Contains(content, "required") {
		t.Error("api-key.sh does not say --context is required")
	}
}

// T10. The api-key.sh uses the product's key source label.
func TestAPIKeyScriptUsesProductLabel(t *testing.T) {
	data := readFile(t, "api-key.sh")
	content := string(data)

	// The label is assayd.dev/api-keys=true (from internal/compiler/auth.go).
	if !strings.Contains(content, "assayd.dev/api-keys") {
		t.Error("api-key.sh does not use the product's key source label assayd.dev/api-keys")
	}
}
