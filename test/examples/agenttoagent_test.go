// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The agents of examples/agent-to-agent, and the script that runs them.
// hack/examples-test.sh runs them on a cluster, as their page says to, where the
// real gateway admits one and refuses the other.

const (
	ordersFolder   = "agent-to-agent/orders"
	helpdeskFolder = "agent-to-agent/helpdesk"
)

// Each side has to name the other. newsletter is refused only because the list
// does not hold it.
func TestTheTwoAgentsNameEachOther(t *testing.T) {
	_, orders := decodeFolder(t, ordersFolder)
	_, helpdesk := decodeFolder(t, helpdeskFolder)
	if want := []assaydv1alpha1.CalledAgent{{Name: orders.Name}}; !slices.Equal(helpdesk.Spec.Agents, want) {
		t.Errorf("helpdesk asks %+v, want %+v", helpdesk.Spec.Agents, want)
	}
	if orders.Spec.Expose == nil || orders.Spec.Expose.A2A == nil {
		t.Fatal("orders has no spec.expose.a2a")
	}
	a2a := orders.Spec.Expose.A2A
	if want := []assaydv1alpha1.AgentCaller{{Name: helpdesk.Name}}; !slices.Equal(a2a.AgentCallers, want) {
		t.Errorf("orders lists %+v, want %+v", a2a.AgentCallers, want)
	}
	if a2a.Auth != "apikey" {
		t.Errorf("orders has auth %q; a list of callers needs apikey", a2a.Auth)
	}
}

// Asked as assayd's eval runner asks, with no other agent there: helpdesk must
// be able to pass while orders is away.
func TestTheTwoAgentsPassTheirOwnQuestions(t *testing.T) {
	for _, folder := range []string{ordersFolder, helpdeskFolder} {
		suite, agent := decodeFolder(t, folder)
		if len(agent.Spec.Gates) != 1 || agent.Spec.Gates[0].EvalSuiteRef != suite.Name {
			t.Errorf("%s: the gates %+v do not name the suite %q", folder, agent.Spec.Gates, suite.Name)
		}
		if digestPattern.MatchString(agent.Spec.Runtime.Image) {
			t.Errorf("%s: the placeholder %q is a valid image reference", folder, agent.Spec.Runtime.Image)
		}
		if got := askMyAgent(t, string(readFile(t, folder+"/agent.py")), agent.Name, suite); !allPassed(got) {
			t.Errorf("%s gets its own question wrong: %+v", folder, got)
		}
	}
}

// helpdesk's ask() is the part a reader copies. The gateway here is a stand-in
// that wants what design 37 has a calling agent send.
func TestHelpdeskAsksOrdersThroughTheGateway(t *testing.T) {
	const address = "orders.default.agents.example"
	_, orders := decodeFolder(t, ordersFolder)
	ordersAddr := startAgent(t, string(readFile(t, ordersFolder+"/agent.py")), orders.Name)

	var mu sync.Mutex
	token, refusal, reply, cut, calls := "first", 0, "", false, 0
	set := func(newToken string, newRefusal int) {
		mu.Lock()
		defer mu.Unlock()
		token, refusal = newToken, newRefusal
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if refusal != 0 {
			http.Error(w, "refused by the gateway", refusal)
			return
		}
		if cut {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "{")
			return
		}
		if reply != "" {
			_, _ = io.WriteString(w, reply)
			return
		}
		got := fmt.Sprintf("%s %s host=%s auth=%s version=%s type=%s", req.Method, req.URL.Path, req.Host,
			req.Header.Get("Authorization"), req.Header.Get("A2A-Version"), req.Header.Get("Content-Type"))
		if want := "POST /message:send host=" + address + " auth=Bearer " + token + " version=1.0 type=application/json"; got != want {
			t.Errorf("the gateway was asked\n%s, want\n%s", got, want)
		}
		body, _ := io.ReadAll(req.Body)
		var sent struct {
			Message struct{ MessageID, Role string }
		}
		if err := json.Unmarshal(body, &sent); err != nil || sent.Message.MessageID == "" || sent.Message.Role != "ROLE_USER" {
			t.Errorf("A2A wants a messageId and the role ROLE_USER, and it sent %s", body)
		}
		resp, err := http.Post("http://"+ordersAddr+"/message:send", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(gateway.Close)

	tokens := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tokens, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Kubernetes keeps entries of its own beside the files, and another agent's
	// name may start the same way.
	if err := os.Mkdir(filepath.Join(tokens, "..data"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("orders-archive.default.agents.example", "wrong")
	write(address, "first")

	source := string(readFile(t, helpdeskFolder+"/agent.py"))
	helpdesk := startAgent(t, source, "helpdesk",
		"ASSAYD_AGENT_GATEWAY_URL="+gateway.URL, "ASSAYD_AGENT_TOKEN_DIR="+tokens)
	answers := func(addr, message, want string) {
		t.Helper()
		suite := &assaydv1alpha1.EvalSuite{}
		suite.Spec.Dataset.Cases = []assaydv1alpha1.EvalCase{{ID: "case", Message: message, Expect: assaydv1alpha1.EvalExpect{Equals: want}}}
		if got := runSuite(t, addr, suite); !allPassed(got) {
			t.Errorf("asked %q, it did not answer %q: %+v", message, want, got)
		}
	}

	answers(helpdesk, "Where is order 1042?", "I asked orders: Order 1042 ships on Friday.")
	answers(helpdesk, "Where is order 1043?", "I asked orders: Order 1043 was delivered on Monday.")
	answers(helpdesk, "Where is order 7?", "I asked orders: I do not know that order.")

	// Kubernetes replaces a token within the hour, while the agent runs.
	write(address, "second")
	set("second", 0)
	answers(helpdesk, "Where is order 1042?", "I asked orders: Order 1042 ships on Friday.")

	set("second", http.StatusForbidden)
	answers(helpdesk, "Where is order 1042?", "I asked orders: refused, this agent is not on the list of orders (HTTP 403)")
	set("second", http.StatusNotFound)
	answers(helpdesk, "Where is order 1042?", "I asked orders: no answer (HTTP 404)")

	// The gateway goes away in the middle of an answer.
	mu.Lock()
	refusal, cut = 0, true
	mu.Unlock()
	answers(helpdesk, "Where is order 1042?", "I asked orders: no answer (IncompleteRead(1 bytes read, 99 more expected))")
	mu.Lock()
	cut = false
	mu.Unlock()

	// What an agent may answer with, besides the one task of these examples.
	for body, want := range map[string]string{
		`{"message":{"parts":[{"text":"Here"},{"data":{}},{"text":"it is"}]}}`: "Here it is",
		`{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[
			{"parts":[{"text":"Here"}]},{"parts":[{"text":"it is"}]}]}}`: "Here it is",
		`{"task":{"status":{"state":"TASK_STATE_COMPLETED"}}}`: "",
		`{"task":{"status":{"state":"TASK_STATE_FAILED"},"artifacts":[
			{"parts":[{"text":"Half of it"}]}]}}`: "no answer (TASK_STATE_FAILED)",
	} {
		mu.Lock()
		refusal, reply = 0, body
		mu.Unlock()
		answers(helpdesk, "Where is order 1042?", "I asked orders: "+want)
	}

	// A gateway that is away, and one that speaks TLS: the token never goes to
	// that one in clear text. The stand-in's certificate is not a trusted one.
	secure := httptest.NewTLSServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(secure.Close)
	for url, want := range map[string]string{
		"http://127.0.0.1:" + strconv.Itoa(getFreePort(t)): "I asked orders: no answer ([Errno",
		secure.URL: "I asked orders: no answer ([SSL: CERTIFICATE_VERIFY_FAILED]",
	} {
		addr := startAgent(t, source, "helpdesk", "ASSAYD_AGENT_GATEWAY_URL="+url, "ASSAYD_AGENT_TOKEN_DIR="+tokens)
		suite := &assaydv1alpha1.EvalSuite{}
		suite.Spec.Dataset.Cases = []assaydv1alpha1.EvalCase{{ID: "case", Message: "An order", Expect: assaydv1alpha1.EvalExpect{Contains: want}}}
		if got := runSuite(t, addr, suite); !allPassed(got) {
			t.Errorf("with the gateway at %s it did not answer %q: %+v", url, want, got)
		}
	}

	mu.Lock()
	before := calls
	mu.Unlock()
	const noToken = "I asked orders: no token for orders. Name it under agents in agent.yaml"
	if err := os.Remove(filepath.Join(tokens, address)); err != nil {
		t.Fatal(err)
	}
	answers(helpdesk, "Where is order 1042?", noToken)
	// assayd sets neither variable for an Agent that names no other.
	answers(startAgent(t, source, "helpdesk"), "Where is order 1042?", noToken)
	mu.Lock()
	defer mu.Unlock()
	if calls != before {
		t.Error("it asked without a token")
	}
}

const runStub = `#!/bin/bash
D="%s"
if [[ "$(basename "$0")" == kubectl ]]; then
  echo "kubectl $*" >> "$D/log"
  if [[ -f "$D/fails-kubectl" ]]; then echo "no route to host" >&2; exit 1; fi
  n=$(($(cat "$D/looks" 2>/dev/null || echo 0) + 1)); echo "$n" > "$D/looks"
  while [[ ! -f "$D/orders-$n.json" ]]; do n=$((n - 1)); done
  cat "$D/orders-$n.json"
  exit
fi
name="$(basename "$1")"
echo "try $name: ${2:-}, from $PWD" >> "$D/log"
cp -R "$1" "$D/tried-$name"
if [[ -f "$D/fails-$name" ]]; then exit 7; fi
`

// run.sh, with try.sh and kubectl replaced by stubs.
func TestTheRunScript(t *testing.T) {
	orders := func(generation, observed int, status, reason string) string {
		return fmt.Sprintf(`{"metadata":{"generation":%d},"status":{"conditions":[
			{"type":"Ready","status":"True","observedGeneration":%d,"reason":"Other","message":"other"},
			{"type":"AgentCallersApplied","status":%q,"observedGeneration":%d,"reason":%q,"message":"the message"}]}}`,
			generation, generation, status, observed, reason)
	}
	const all = "try orders: |look|try helpdesk: Where is order 1042?|try newsletter: Where is order 1042?"
	applied := orders(3, 3, "True", "Applied")
	for name, tc := range map[string]struct {
		looks []string // what the cluster says of orders, look by look
		fails string   // the agent that try.sh fails for
		args  []string
		code  int
		want  string
		log   string
	}{
		"it works":                  {looks: []string{applied}, want: "3 of 3", log: all},
		"the list takes a moment":   {looks: []string{orders(3, 3, "False", "NotYet"), applied}, log: strings.Replace(all, "look", "look|look", 1)},
		"the report is an old one":  {looks: []string{orders(3, 2, "True", "Applied"), applied}, log: strings.Replace(all, "look", "look|look", 1)},
		"there is no report yet":    {looks: []string{`{"metadata":{"generation":1}}`, applied}, log: strings.Replace(all, "look", "look|look", 1)},
		"the list is never applied": {looks: []string{orders(3, 3, "False", "Refused")}, code: 1, want: "    Refused: the message\nerror: orders' list of callers was not in force after 60 seconds.", log: "try orders: |look|look"},
		"never a report":            {looks: []string{`{"metadata":{"generation":1}}`}, code: 1, want: "    assayd has not said anything about the list yet.\n", log: "try orders: |look|look"},
		"the cluster is away":       {looks: []string{applied}, fails: "kubectl", code: 1, want: "no route to host\n    the cluster did not answer\nerror: ", log: "try orders: |look|look"},
		"orders fails":              {looks: []string{applied}, fails: "orders", code: 7, log: "try orders: "},
		"helpdesk fails":            {looks: []string{applied}, fails: "helpdesk", code: 7, log: "try orders: |look|try helpdesk: Where is order 1042?"},
		"newsletter fails":          {looks: []string{applied}, fails: "newsletter", code: 7, log: all},
		"an argument":               {looks: []string{applied}, args: []string{"x"}, code: 2, want: "Usage: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, "repo")
			example := filepath.Join(root, "examples", "agent-to-agent")
			if err := os.CopyFS(example, os.DirFS(filepath.Join(examplesDir(t), "agent-to-agent"))); err != nil {
				t.Fatal(err)
			}
			state := filepath.Join(dir, "assayd-quickstart-stub")
			stub := fmt.Sprintf(runStub, dir)
			files := map[string]string{
				filepath.Join(state, "kubeconfig"):        "\n",
				filepath.Join(root, "examples", "try.sh"): stub,
				filepath.Join(dir, "bin", "kubectl"):      stub,
				filepath.Join(dir, "bin", "sleep"):        "#!/bin/bash\n",
				filepath.Join(dir, "bin", "date"):         fmt.Sprintf("#!/bin/bash\nn=$(($(cat %[1]q 2>/dev/null || echo 0) + 31)); echo $n | tee %[1]q\n", filepath.Join(dir, "clock")),
				filepath.Join(dir, "fails-"+tc.fails):     "",
			}
			for i, look := range tc.looks {
				files[filepath.Join(dir, fmt.Sprintf("orders-%d.json", i+1))] = look
			}
			for path, content := range files {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(example, "run.sh"), tc.args...)
			cmd.WaitDelay = time.Second
			cmd.Dir = dir // not the repository's root, which the script goes to
			cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "TMPDIR=" + dir, "HOME=" + dir, "CLUSTER=stub"}
			out, runErr := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != tc.code || !strings.Contains(string(out), tc.want) {
				t.Errorf("exit code %d, want %d and %q (run error: %v; process: %v; context: %v):\n%s",
					code, tc.code, tc.want, runErr, cmd.ProcessState, ctx.Err(), out)
			}

			record, _ := os.ReadFile(filepath.Join(dir, "log"))
			got := strings.ReplaceAll(strings.TrimSuffix(string(record), "\n"), ", from "+root, "")
			got = strings.ReplaceAll(got, "kubectl --kubeconfig "+state+"/kubeconfig --context kind-stub --request-timeout=10s -n default get agent orders -o json", "look")
			if want := strings.ReplaceAll(tc.log, "|", "\n"); got != want {
				t.Errorf("it did\n%s\nwant\n%s\nand printed\n%s", got, want, out)
			}
			if left, _ := filepath.Glob(filepath.Join(state, "run.*")); len(left) != 0 {
				t.Errorf("it left %v", left)
			}
			if tc.log != all {
				return
			}
			// newsletter is helpdesk with the name changed, and nothing else.
			for _, file := range []string{"agent.py", "agent.yaml", "Dockerfile"} {
				data, err := os.ReadFile(filepath.Join(dir, "tried-newsletter", file))
				if err != nil {
					t.Fatal(err)
				}
				if want := strings.ReplaceAll(string(readFile(t, helpdeskFolder+"/"+file)), "helpdesk", "newsletter"); string(data) != want {
					t.Errorf("newsletter's %s is\n%s", file, data)
				}
			}
		})
	}
}
