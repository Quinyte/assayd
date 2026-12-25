// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// The Google ADK example (#338) runs in the k3d e2e. These rows hold what a
// change to one of its files could break without a cluster saying so, or say so
// sooner.

// Both Agent manifests are the same Agent but for the wrong answer, so the held
// revision in the guide is held for its answer.
func TestTheADKBadRevisionDiffersOnlyInItsAnswer(t *testing.T) {
	good, bad := decodeAgent(t, "google-adk/agent.yaml"), decodeAgent(t, "google-adk/bad-revision.yaml")
	env := bad.Spec.Runtime.Env
	want := corev1.EnvVar{Name: "STAND_IN_ANSWER", Value: "Lyon"}
	if n := len(env); n == 0 || env[n-1] != want {
		t.Fatalf("bad-revision.yaml's env is %v, want it to end in %v", env, want)
	}
	bad.Spec.Runtime.Env = env[:len(env)-1]
	if !equality.Semantic.DeepEqual(good, bad) {
		t.Errorf("without the wrong answer, bad-revision.yaml is not agent.yaml:\n%+v\n%+v", good, bad)
	}
}

// The operator refuses a card whose name is not the Agent's, and ADK refuses a
// name that is not a Python identifier.
func TestTheADKAgentIsNamedAsItsCardIs(t *testing.T) {
	a := decodeAgent(t, "google-adk/agent.yaml")
	if !slices.Contains(a.Spec.Runtime.Env, corev1.EnvVar{Name: "AGENT_NAME", Value: a.Name}) {
		t.Errorf("agent.yaml's env %v does not set AGENT_NAME to the Agent's name, %q", a.Spec.Runtime.Env, a.Name)
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9]*$`).MatchString(a.Name) {
		t.Errorf("ADK does not accept %q as an agent's name", a.Name)
	}
}

// The placeholder has to be one the Agent CRD refuses, so that a reader who
// skips the sed is told, and one the guide's sed replaces.
func TestTheADKImagePlaceholdersAreRefusedAndReplaced(t *testing.T) {
	guide := string(readFile(t, "google-adk/README.md"))
	for file, placeholder := range map[string]string{
		"agent.yaml": "AGENT_IMAGE", "bad-revision.yaml": "AGENT_IMAGE", "tool-server.yaml": "TOOL_IMAGE",
	} {
		if n := strings.Count(string(readFile(t, "google-adk/"+file)), "image: "+placeholder+"\n"); n != 1 {
			t.Errorf("%s has %d lines `image: %s`, want 1", file, n, placeholder)
		}
		sed := `sed "s|` + placeholder + `$|$` + placeholder + `|" examples/google-adk/` + file
		if !strings.Contains(guide, sed) {
			t.Errorf("the guide does not fill in %s with `%s`", file, sed)
		}
		if digestPattern.MatchString(placeholder) {
			t.Errorf("%s would pass as a digest-pinned image", placeholder)
		}
	}
}

// The suite is the one the Agent gates on, and asks for no tool: a first
// version has no tool route until it is published (#317).
func TestTheADKSuiteNeedsNoTool(t *testing.T) {
	a, s := decodeAgent(t, "google-adk/agent.yaml"), decodeSuite(t, "google-adk/suite.yaml")
	if len(a.Spec.Gates) != 1 || a.Spec.Gates[0].EvalSuiteRef != s.Name {
		t.Errorf("agent.yaml gates on %v, want only %q", a.Spec.Gates, s.Name)
	}
	if len(s.Spec.Dataset.Cases) == 0 {
		t.Fatal("suite.yaml has no cases")
	}
	for _, c := range s.Spec.Dataset.Cases {
		if strings.HasPrefix(c.Message, "use ") {
			t.Errorf("case %s asks for a tool: %q", c.ID, c.Message)
		}
	}
}

// Every package in the image is pinned to one version with its hashes, and the
// Dockerfile installs nothing else.
func TestTheADKImageInstallsOnlyHashedPackages(t *testing.T) {
	if d := string(readFile(t, "google-adk/Dockerfile")); strings.Count(d, "pip install") != 1 ||
		!strings.Contains(d, "pip install --no-cache-dir --require-hashes -r requirements.txt\n") {
		t.Error("the Dockerfile does not install requirements.txt, and only it, with --require-hashes")
	}
	in := regexp.MustCompile(`(?m)^google-adk\[[a-z0-9,]+\]==(\S+)$`).FindSubmatch(readFile(t, "google-adk/requirements.in"))
	if in == nil {
		t.Fatal("requirements.in does not pin google-adk")
	}
	if !regexp.MustCompile(`(?m)^google-adk(\[[a-z0-9,]+\])?==` + regexp.QuoteMeta(string(in[1])) + ` \\$`).
		Match(readFile(t, "google-adk/requirements.txt")) {
		t.Errorf("requirements.txt does not lock google-adk %s, which requirements.in asks for", in[1])
	}
}
