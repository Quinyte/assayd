// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalclient"
)

// The agent of examples/my-agent, which a reader copies and changes.
// hack/examples-test.sh runs it on a cluster, as its page says to.

// decodeFolder reads a folder's agent.yaml: its EvalSuite and its Agent, in that
// order, so that the suite exists when the Agent names it.
func decodeFolder(t *testing.T, folder string) (*assaydv1alpha1.EvalSuite, *assaydv1alpha1.Agent) {
	t.Helper()
	docs := bytes.Split(readFile(t, folder+"/agent.yaml"), []byte("\n---\n"))
	if len(docs) != 2 {
		t.Fatalf("agent.yaml holds %d objects, want the EvalSuite and the Agent", len(docs))
	}
	var suite assaydv1alpha1.EvalSuite
	if err := yaml.UnmarshalStrict(docs[0], &suite); err != nil {
		t.Fatalf("decode the EvalSuite: %v", err)
	}
	var agent assaydv1alpha1.Agent
	if err := yaml.UnmarshalStrict(docs[1], &agent); err != nil {
		t.Fatalf("decode the Agent: %v", err)
	}
	return &suite, &agent
}

// The page renames a copy with one sed command that replaces the first match
// on each line, and says how often the name occurs.
func TestMyAgentCarriesItsNameWhereThePageSays(t *testing.T) {
	suite, agent := decodeFolder(t, "my-agent")
	if agent.Name != "my-agent" {
		t.Errorf("the Agent is named %q, and the page's sed command replaces my-agent", agent.Name)
	}
	if len(agent.Spec.Gates) != 1 || agent.Spec.Gates[0].EvalSuiteRef != suite.Name {
		t.Errorf("the Agent's gates %+v do not name the suite %q", agent.Spec.Gates, suite.Name)
	}
	for file, want := range map[string]int{"agent.py": 1, "agent.yaml": 3} {
		data := string(readFile(t, "my-agent/"+file))
		lines := 0
		for _, line := range strings.Split(data, "\n") {
			if strings.Contains(line, agent.Name) {
				lines++
			}
		}
		if all := strings.Count(data, agent.Name); all != want || lines != want {
			t.Errorf("%s holds the name %d times on %d lines, want %d lines with one each", file, all, lines, want)
		}
	}
}

// Applied by hand, the placeholder must not pass for an image.
func TestMyAgentsPlaceholderIsNotAnImage(t *testing.T) {
	_, agent := decodeFolder(t, "my-agent")
	if image := agent.Spec.Runtime.Image; digestPattern.MatchString(image) {
		t.Errorf("the placeholder %q is a valid image reference", image)
	}
}

// The real agent.py, asked by the client that assayd's eval runner uses.
func TestMyAgentPassesItsOwnQuestions(t *testing.T) {
	suite, agent := decodeFolder(t, "my-agent")
	source := string(readFile(t, "my-agent/agent.py"))

	if got := askMyAgent(t, source, agent.Name, suite); !allPassed(got) {
		t.Errorf("the agent gets its own question wrong: %+v", got)
	}
	// What the page has the reader change, to see it held.
	broken := strings.Replace(source, "Hello, ", "Goodbye, ", 1)
	if broken == source {
		t.Fatal("agent.py does not say Hello, which the page has the reader change")
	}
	if got := askMyAgent(t, broken, agent.Name, suite); allPassed(got) {
		t.Errorf("the changed answer still passes: %+v", got)
	}
}

func allPassed(outcomes map[string]evalclient.Outcome) bool {
	for _, outcome := range outcomes {
		if !outcome.Passed {
			return false
		}
	}
	return len(outcomes) > 0
}

// askMyAgent runs agent.py and asks it the suite.
func askMyAgent(t *testing.T, source, name string, suite *assaydv1alpha1.EvalSuite) map[string]evalclient.Outcome {
	t.Helper()
	return runSuite(t, startAgent(t, source, name), suite)
}

// startAgent runs agent.py on a free port, with env added to the environment,
// checks its card, and returns its address.
func startAgent(t *testing.T, source, name string, env ...string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("this test runs agent.py: %v", err)
	}
	port := getFreePort(t)
	const listen = `(("", 8080), `
	if !strings.Contains(source, listen) {
		t.Fatal(`agent.py does not listen on ("", 8080), the port assayd calls`)
	}
	file := filepath.Join(t.TempDir(), "agent.py")
	if err := os.WriteFile(file, []byte(strings.Replace(source, listen, `(("127.0.0.1", `+strconv.Itoa(port)+"), ", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, file)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr := "127.0.0.1:" + strconv.Itoa(port)
	cardURL := "http://" + addr + "/.well-known/agent-card.json"
	waitForReady(t, cardURL, 10*time.Second)
	resp, err := http.Get(cardURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var card struct{ Name string }
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		t.Fatal(err)
	}
	if card.Name != name {
		t.Errorf("the card names %q and agent.yaml names %q; assayd refuses the version", card.Name, name)
	}
	return addr
}
