// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// examples/try.sh against stubs of docker and kubectl. hack/examples-test.sh
// runs it on a cluster; these rows are what a cluster does not show on demand:
// a verdict on an older version of the Agent, and each way to get it wrong.
// curl, jq and openssl are the real ones, and the gateway is a server here.

const (
	tryDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	tryAddress = "localhost:5007"
	tryKey     = "Authorization: Bearer feedface"
)

type obj = map[string]any

func tryCard(binding, url string) string {
	return fmt.Sprintf(`{"name":"my-agent","supportedInterfaces":[{"protocolBinding":%q,"protocolVersion":"1.0","url":%q}]}`, binding, url)
}

type tryRun struct {
	dir, stateDir, folder string
	gateway               *httptest.Server
	asked                 []string // what the gateway was asked
	answers               []func(http.ResponseWriter)
	cardPath, card        string // what the agent says of itself, and where
	cardAsks, refusals    int    // the gateway does not know the key for the first refusals
	env                   []string
	mu                    sync.Mutex // the gateway holds it while it answers
}

const tryStub = `#!/bin/bash
D="%s"
tool="$(basename "$0")"
printf '%%s KUBECONFIG=%%s %%s\n' "$tool" "${KUBECONFIG:-}" "$*" >> "$D/log"
args=" $* "
show() { if [[ -f "$D/$1" ]]; then cat "$D/$1"; fi; }
case "$tool$args" in
  "docker info "*) show docker-down >&2; [[ ! -f "$D/docker-down" ]] ;;
  "docker build "*) show build-error >&2; [[ ! -f "$D/build-error" ]] ;;
  "docker push "*) show push-error >&2; [[ ! -f "$D/push-error" ]] ;;
  "docker image inspect "*) show digests ;;
  *" --raw /readyz "*) show cluster-down >&2; [[ ! -f "$D/cluster-down" ]] ;;
  *" create --dry-run=client "*) show objects.json ;;
  *" get evalsuite "*) if [[ -f "$D/applied.json" ]]; then show suite-after.json; else show suite-before.json; fi ;;
  *" get agent "*" --ignore-not-found "*) show before.json ;;
  *" get agent "*)
    n=$(($(cat "$D/reads" 2>/dev/null || echo 0) + 1)); echo "$n" > "$D/reads"
    while [[ ! -f "$D/agent-$n.json" ]]; do n=$((n - 1)); done
    cat "$D/agent-$n.json" ;;
  *" apply -f - "*) cat > "$D/applied.json"; echo applied ;;
  *" annotate agent "*) ;;
  *" get pods "*) if [[ -f "$D/pods.json" ]]; then show pods.json; else echo '{"items":[]}'; fi ;;
  *" logs "*" --previous=true "*) show previous.log; [[ -f "$D/previous.log" ]] ;;
  *" logs "*) show current.log ;;
  *" get httproute my-agent-serving "*) printf my-agent.default.agents.example ;;
  *" get namespace -l assayd.dev/agent-namespace=default "*) printf assayd-run-default ;;
  *" get configmap assayd-api-keys "*) echo "Error from server (NotFound)" >&2; exit 1 ;;
  *" -n assayd-run-default create -f - "*) cat > "$D/key-map" ;;
  *" port-forward svc/assayd :8080 "*) echo $$ > "$D/forwarding"; echo "Forwarding from 127.0.0.1:$(cat "$D/gateway-port") -> 8080"; exec sleep 60 ;;
  *) echo "the stub does not know: $tool$args" >&2; exit 99 ;;
esac
`

func newTryRun(t *testing.T) *tryRun {
	t.Helper()
	dir := t.TempDir()
	r := &tryRun{dir: dir, stateDir: filepath.Join(dir, "assayd-quickstart-stub"), folder: filepath.Join(dir, "my-agent"),
		cardPath: "/.well-known/agent-card.json", card: tryCard("HTTP+JSON", "http://localhost:8080")}
	r.gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if req.Method == http.MethodGet && req.URL.Path == r.cardPath {
			r.cardAsks++
			if r.cardAsks <= r.refusals {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, r.card)
			return
		}
		body, _ := io.ReadAll(req.Body)
		var ask struct {
			Message struct{ Parts []struct{ Text string } }
		}
		var call struct {
			JSONRPC, ID, Method string
			Params              json.RawMessage
		}
		if _ = json.Unmarshal(body, &call); call.JSONRPC == "2.0" && call.ID == "1" && call.Method == "SendMessage" {
			body = call.Params
		} else if strings.Contains(r.card, "JSONRPC") && !strings.Contains(r.card, "HTTP+JSON") {
			http.Error(w, "not JSON-RPC", http.StatusBadRequest)
			return
		}
		_ = json.Unmarshal(body, &ask)
		if len(ask.Message.Parts) != 1 || req.Header.Get("A2A-Version") != "1.0" {
			http.Error(w, "not one part of A2A 1.0", http.StatusBadRequest)
			return
		}
		r.asked = append(r.asked, fmt.Sprintf("%s %s host=%s key=%s: %s", req.Method, req.URL.Path, req.Host,
			strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), ask.Message.Parts[0].Text))
		if len(r.answers) >= len(r.asked) {
			r.answers[len(r.asked)-1](w)
			return
		}
		_, _ = fmt.Fprintf(w, `{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":"I heard %s"}]}]}}`, ask.Message.Parts[0].Text)
	}))
	t.Cleanup(r.gateway.Close)
	gateway, err := url.Parse(r.gateway.URL)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range []string{r.stateDir, r.folder, filepath.Join(dir, "bin")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"docker", "kubectl"} {
		if err := os.WriteFile(filepath.Join(dir, "bin", tool), fmt.Appendf(nil, tryStub, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.write(t, "gateway-port", gateway.Port())
	r.write(t, "my-agent/Dockerfile", "FROM scratch\n")
	r.write(t, "my-agent/agent.yaml", "read by the kubectl stub\n")
	r.write(t, "assayd-quickstart-stub/kubeconfig", "")
	r.write(t, "assayd-quickstart-stub/registry-address", tryAddress+"\n")
	r.write(t, "assayd-quickstart-stub/try-api-key", tryKey)
	// The same image can be known by another registry's name too.
	r.write(t, "digests", "ghcr.io/someone/my-agent@sha256:2222\n"+tryAddress+"/my-agent@"+tryDigest+"\n")
	r.objects(t, trySuite("Ada", "Hello, Ada"), tryAgent())
	r.suite(t, "suite-after.json", trySuite("Ada", "Hello, Ada"))
	return r
}

func (r *tryRun) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *tryRun) writeJSON(t *testing.T, name string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	r.write(t, name, string(data))
}

// objects is what kubectl reads agent.yaml as: one JSON document per object.
func (r *tryRun) objects(t *testing.T, objects ...obj) {
	t.Helper()
	var out strings.Builder
	for _, o := range objects {
		data, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(append(data, '\n'))
	}
	r.write(t, "objects.json", out.String())
}

// slowClock is one on which each look takes 50 seconds.
func (r *tryRun) slowClock(t *testing.T) {
	t.Helper()
	clock := fmt.Sprintf("#!/bin/bash\nn=$(($(cat %[1]q 2>/dev/null || echo 0) + 50)); echo $n | tee %[1]q\n", filepath.Join(r.dir, "clock"))
	if err := os.WriteFile(filepath.Join(r.dir, "bin", "date"), []byte(clock), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (r *tryRun) suite(t *testing.T, name string, suite obj) { t.Helper(); r.writeJSON(t, name, suite) }

func (r *tryRun) run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(filepath.Join(examplesDir(t), "try.sh"), args...)
	cmd.Dir = r.dir
	cmd.Env = []string{"PATH=" + filepath.Join(r.dir, "bin") + ":" + os.Getenv("PATH"), "TMPDIR=" + r.dir,
		"HOME=" + r.dir, "CLUSTER=stub"}
	// The script asks the gateway from another process, so only this lock tells the
	// race detector that a test sets the gateway up before and reads it after.
	r.mu.Lock()
	cmd.Env = append(cmd.Env, r.env...)
	r.mu.Unlock()
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		t.Fatal(err)
	}
	if pid, err := os.ReadFile(filepath.Join(r.dir, "forwarding")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(pid))); err != nil || syscall.Kill(n, 0) != syscall.ESRCH {
			t.Errorf("it left kubectl port-forward running, process %s", pid)
		}
	}
	return out.String(), errs.String(), cmd.ProcessState.ExitCode()
}

func (r *tryRun) log(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, "log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (r *tryRun) ran(t *testing.T, part string) bool {
	return slices.ContainsFunc(r.log(t), func(line string) bool { return strings.Contains(line, part) })
}

func trySuite(message, contains string) obj {
	return obj{"apiVersion": "assayd.dev/v1alpha1", "kind": "EvalSuite", "metadata": obj{"name": "my-agent-suite"},
		"spec": obj{"dataset": obj{"cases": []obj{{"id": "greets", "message": message, "expect": obj{"contains": contains}}}}}}
}

func tryAgent() obj {
	return obj{"apiVersion": "assayd.dev/v1alpha1", "kind": "Agent", "metadata": obj{"name": "my-agent"},
		"spec": obj{"runtime": obj{"image": "AGENT_IMAGE"}, "gates": []obj{{"evalSuiteRef": "my-agent-suite"}}}}
}

// status is an Agent as the cluster holds it, at generation 5. A condition is
// TYPE STATUS REASON GENERATION MESSAGE.
func status(active, candidate string, conditions ...[5]any) obj {
	var list []obj
	for _, c := range conditions {
		list = append(list, obj{"type": c[0], "status": c[1], "reason": c[2], "observedGeneration": c[3], "message": c[4]})
	}
	s := obj{"conditions": list}
	if active != "" {
		s["activeRevision"] = active
	}
	if candidate != "" {
		s["candidateRevision"], s["candidateRevisionDigest"] = candidate, "sha256:"+candidate
	}
	s["observedGeneration"] = 5
	return obj{"metadata": obj{"name": "my-agent", "generation": 5}, "status": s}
}

// old is the Agent before assayd has looked at the newest change.
func old(agent obj) obj {
	agent["status"].(obj)["observedGeneration"] = 4
	return agent
}

func scored(agent obj, revision, score string, cases ...obj) obj {
	agent["status"].(obj)["eval"] = obj{"revisionDigest": "sha256:" + revision, "score": score, "cases": cases}
	return agent
}

// carded is an Agent whose card assayd has tried to read, for these versions.
func carded(agent obj, revisions ...string) obj {
	var cards []obj
	for _, revision := range revisions {
		cards = append(cards, obj{"revisionDigest": "sha256:" + revision})
	}
	agent["status"].(obj)["cards"] = cards
	return agent
}

var (
	gatePassed   = [5]any{"GatesPassed", "True", "EvalPassed", 5, "1/1"}
	gateFailed   = [5]any{"GatesPassed", "False", "EvalFailed", 5, "0/1, questions A"}
	gateFailedB  = [5]any{"GatesPassed", "False", "EvalFailed", 5, "0/1, questions B"}
	gateWaiting  = [5]any{"GatesPassed", "False", "EvalAwaitingCard", 5, "no card yet"}
	ready        = [5]any{"Ready", "True", "Ready", 5, "serving"}
	readyNoKey   = [5]any{"Ready", "False", "ApiKeySourceEmpty", 5, "no key"}
	missedAnswer = obj{"id": "greets", "outcome": "Failed", "reason": "Mismatch"}
)

func TestTryScriptVerdicts(t *testing.T) {
	passed := func(active string) obj { return scored(status(active, "", gatePassed, ready), active, "1/1") }
	held := func(gate [5]any) obj { return scored(status("v1", "v2", gate, ready), "v2", "0/1", missedAnswer) }

	noSecret := [5]any{"Ready", "False", "EnvSourceUnresolved", 5, "no Secret model-key"}
	missing := status("", "v1", noSecret, gateWaiting)
	wrongName := [5]any{"Registered", "False", "CardNameMismatch", 5, "the card says other"}
	const crashing = `{"items":[{"status":{"containerStatuses":[{"state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off"}}}]}}]}`

	for name, tc := range map[string]struct {
		before obj   // the Agent before this run, if any
		after  []obj // what each later look at it shows; the last one stays
		// The questions stored before this run; empty means the same as now.
		questionsBefore string
		files           map[string]string
		args            []string

		wantCode         int
		wantOut, wantErr []string
		dontWant         []string
		wantAsked        string // the question, or empty for none
		annotate         bool
		secret, envFrom  bool // agent.yaml names a Secret, in either of two ways
		wantLooks        int  // how often it looked at the Agent, where that is the point
	}{
		"the first version passes, before there is any key": {
			after:     []obj{status("", "v1"), scored(status("v1", "", gatePassed, readyNoKey), "v1", "1/1")},
			wantOut:   []string{"    passed: 1/1 right\n==> asking it through the gateway: Ada\n    I heard Ada\n"},
			wantAsked: "Ada",
		},
		"a new version passes, and is asked another question": {
			before: passed("v1"), after: []obj{passed("v2")}, args: []string{"Grace"},
			wantOut:   []string{"passed: 1/1 right", "    I heard Grace\n"},
			wantAsked: "Grace",
		},
		// The conditions of the old generation say "passed" of the old version.
		"a verdict on the Agent before this change does not count": {
			before: passed("v1"),
			after: []obj{
				scored(status("v1", "", [5]any{"GatesPassed", "True", "EvalPassed", 4, "1/1"}, [5]any{"Ready", "True", "Ready", 4, ""}), "v1", "1/1"),
				held(gateFailed)},
			wantCode: 1, wantOut: []string{"HELD:"}, dontWant: []string{"passed:", "already serves"}, wantAsked: "Ada",
		},
		"a pass counts only once no version waits to take over": {
			before:  passed("v1"),
			after:   []obj{scored(status("v1", "v2", gatePassed, ready), "v2", "1/1"), passed("v2")},
			wantOut: []string{"passed: 1/1 right"}, dontWant: []string{"already serves"}, wantAsked: "Ada",
		},
		"nothing changed": {
			before: passed("v1"), after: []obj{passed("v1")},
			wantOut:  []string{"this version already serves"},
			dontWant: []string{"passed:", "NOTE"}, wantAsked: "Ada", wantLooks: 1,
		},
		"only the questions of a serving version changed": {
			before: passed("v1"), after: []obj{passed("v1")}, questionsBefore: "Hello, Bob",
			wantOut:   []string{"this version already serves", "They are asked of the next version, NOT of this one."},
			wantAsked: "Ada", annotate: true,
		},
		"held, and the version before it answers": {
			before: passed("v1"), after: []obj{held(gateFailed)}, files: map[string]string{"current.log": "asked 'Ada'\n"},
			wantCode: 1,
			wantOut: []string{"HELD: this version got a question wrong, so it gets no traffic.\n    greets (Mismatch)\n" +
				"      asked:    Ada\n      expected: contains \"Hello, Ada\"\n    The version's own log:\n      asked 'Ada'\n" +
				"==> the version before it still answers: Ada\n    I heard Ada\n"},
			wantAsked: "Ada",
		},
		"the first version is held": {
			after:    []obj{scored(status("", "v1", gateFailed), "v1", "0/1", missedAnswer)},
			wantCode: 1, wantOut: []string{"HELD:", "No version of my-agent has passed yet, so nothing answers callers."},
		},
		// assayd keeps that the version failed, and not its answers.
		"held for a pair that failed before": {
			before: passed("v1"),
			after: []obj{scored(status("v1", "v2", [5]any{"GatesPassed", "False", "EvalPairAlreadyFailed", 5, "failed before"}, ready),
				"v2", "")},
			wantCode: 1, wantOut: []string{"HELD:", "    You ran this version before. It got a question wrong then, so assayd does not ask it again."}, dontWant: []string{"greets (Mismatch)"}, wantAsked: "Ada",
		},
		"held, then only the questions were corrected": {
			before: held(gateFailed), after: []obj{held(gateFailed), held(gateFailed), passed("v2")}, questionsBefore: "Hello, Bob",
			wantOut: []string{"passed: 1/1 right"}, dontWant: []string{"HELD"}, wantAsked: "Ada", annotate: true,
		},
		"held, and still wrong with the new questions": {
			before: held(gateFailed), after: []obj{held(gateFailed), held(gateFailedB)}, questionsBefore: "Hello, Bob",
			wantCode: 1, wantOut: []string{"HELD"}, wantAsked: "Ada", annotate: true,
		},
		"held, and run again with nothing changed": {
			before: held(gateFailed), after: []obj{held(gateFailed)},
			wantCode: 1, wantOut: []string{"HELD"}, wantAsked: "Ada",
		},
		"the card is wrong": {
			after: []obj{carded(status("", "v1", [5]any{"Registered", "False", "CardNameMismatch", 5, "the card says other"},
				gateWaiting), "v1")},
			wantCode: 1, wantErr: []string{"    CardNameMismatch: the card says other\nerror: assayd cannot ask this version anything"},
			dontWant: []string{"EvalAwaitingCard"},
		},
		"the agent serves no card": {
			after:    []obj{carded(status("", "v1", [5]any{"Registered", "False", "CardUnreachable", 5, "status 404"}, gateWaiting), "v1")},
			wantCode: 1, wantErr: []string{"CardUnreachable: status 404"},
		},
		"the agent is still starting": {
			after: []obj{carded(status("", "v1", [5]any{"Registered", "False", "CardUnreachable", 5, "connection refused"}, gateWaiting), "v1"),
				passed("v1")},
			wantOut: []string{"passed: 1/1 right"}, wantAsked: "Ada",
		},
		"the card has no binding to ask over": {
			after:    []obj{status("", "v1", [5]any{"GatesPassed", "False", "EvalBindingUnsupported", 5, "gRPC only"})},
			wantCode: 1, wantErr: []string{"EvalBindingUnsupported: gRPC only"},
		},
		// The version before, held, is what the other conditions still speak of.
		"a Secret was deleted": {
			before: held(gateFailed), after: []obj{scored(status("v1", "v2", gateFailed, noSecret), "v2", "0/1", missedAnswer)}, secret: true,
			wantCode: 1, wantErr: []string{"    no Secret model-key\n"}, dontWant: []string{"HELD"}, annotate: true,
		},
		"a wrong Secret broke the card, was corrected, and the new version is starting": {
			before: carded(status("v1", "v2", wrongName, gateWaiting, ready), "v2"),
			after:  []obj{carded(status("v1", "v3", wrongName, gateWaiting, ready), "v2"), passed("v3")}, secret: true,
			wantOut: []string{"passed: 1/1 right"}, wantAsked: "Ada", annotate: true,
		},
		"a Secret is missing": {
			after:    []obj{missing},
			wantCode: 1, wantErr: []string{"    no Secret model-key\n", "names a Secret or ConfigMap that is not in the namespace 'default'"},
		},
		"it crashes, and is starting again": {
			after: []obj{status("", "v1", gateWaiting)},
			files: map[string]string{"previous.log": "SyntaxError\n", "current.log": "NOT THIS ONE\n",
				"pods.json": crashing},
			wantCode: 1, wantErr: []string{"The new version does not start. It gets no traffic.\n    CrashLoopBackOff: back-off\n    SyntaxError\n"},
			dontWant: []string{"NOT THIS ONE"},
		},
		// v2 crashed, and assayd has not seen its correction yet.
		"the version before this change crashes": {
			before: status("v1", "v2", gateWaiting, ready), after: []obj{old(status("v1", "v2", gateWaiting, ready)), passed("v3")},
			files:   map[string]string{"pods.json": crashing},
			wantOut: []string{"passed: 1/1 right"}, dontWant: []string{"does not start"}, wantAsked: "Ada",
		},
		"a missing Secret was made, then run again": {
			before: missing, after: []obj{missing, missing, passed("v1")}, secret: true,
			wantOut: []string{"passed: 1/1 right"}, wantAsked: "Ada", annotate: true,
		},
		"a missing Secret is still missing": {
			before: missing, after: []obj{missing}, secret: true,
			wantCode: 1, wantErr: []string{"names a Secret or ConfigMap that is not in the namespace"}, annotate: true,
		},
		"a wrong Secret was corrected, then run again": {
			before: held(gateFailed), after: []obj{held(gateFailed), held(gateFailed), passed("v3")}, envFrom: true,
			wantOut: []string{"passed: 1/1 right"}, dontWant: []string{"HELD"}, wantAsked: "Ada", annotate: true, wantLooks: 3,
		},
		"the Secret of a crashing version was corrected": {
			before: status("v1", "v2", gateWaiting, ready), after: []obj{status("v1", "v2", gateWaiting, ready), passed("v3")}, secret: true,
			files:   map[string]string{"pods.json": crashing},
			wantOut: []string{"passed: 1/1 right"}, dontWant: []string{"does not start"}, wantAsked: "Ada", annotate: true,
		},
		"the Secret of a serving version was made wrong": {
			before: passed("v1"), after: []obj{passed("v1"), held(gateFailed)}, secret: true,
			wantCode: 1, wantOut: []string{"HELD"}, dontWant: []string{"already serves"}, wantAsked: "Ada", annotate: true,
		},
		"its container is still being made": {
			after: []obj{status("", "v1", gateWaiting), passed("v1")},
			files: map[string]string{
				"pods.json": `{"items":[{"status":{"containerStatuses":[{"state":{"waiting":{"reason":"ContainerCreating"}}}]}}]}`},
			wantOut: []string{"passed: 1/1 right"}, wantAsked: "Ada",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			if tc.before != nil {
				r.writeJSON(t, "before.json", tc.before)
				r.suite(t, "suite-before.json", trySuite("Ada", "Hello, Ada"))
				// The reader's own cluster, which must stay out of this.
				r.env = []string{"KUBECONFIG=/the/readers/own"}
			}
			if tc.secret || tc.envFrom {
				agent := tryAgent()
				runtime := agent["spec"].(obj)["runtime"].(obj)
				if tc.envFrom {
					runtime["envFrom"] = []obj{{"secretRef": obj{"name": "model-key"}}}
				} else {
					runtime["env"] = []obj{{"name": "LANG", "value": "C"}, {"name": "MODEL_API_KEY",
						"valueFrom": obj{"secretKeyRef": obj{"name": "model-key", "key": "key"}}}}
				}
				r.objects(t, trySuite("Ada", "Hello, Ada"), agent)
			}
			if tc.questionsBefore != "" {
				r.suite(t, "suite-before.json", trySuite("Ada", tc.questionsBefore))
			}
			for i, a := range tc.after {
				r.writeJSON(t, fmt.Sprintf("agent-%d.json", i+1), a)
			}
			for file, content := range tc.files {
				r.write(t, file, content)
			}

			stdout, stderr, code := r.run(t, append([]string{r.folder}, tc.args...)...)
			if code != tc.wantCode {
				t.Errorf("exit code %d, want %d", code, tc.wantCode)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout does not say:\n%s", want)
				}
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr does not say:\n%s", want)
				}
			}
			for _, bad := range tc.dontWant {
				if strings.Contains(stdout+stderr, bad) {
					t.Errorf("the output says %q", bad)
				}
			}
			var wantAsked []string
			if tc.wantAsked != "" {
				key, err := os.ReadFile(filepath.Join(r.stateDir, "try-api-key"))
				if err != nil {
					t.Fatal(err)
				}
				wantAsked = []string{"POST /message:send host=my-agent.default.agents.example key=" +
					strings.TrimPrefix(string(key), "Authorization: Bearer ") + ": " + tc.wantAsked}
			}
			if !slices.Equal(r.asked, wantAsked) {
				t.Errorf("the gateway was asked %q, want %q", r.asked, wantAsked)
			}
			if got := r.ran(t, " annotate agent my-agent --overwrite tried-at="); got != tc.annotate {
				t.Errorf("assayd was woken: %v, want %v", got, tc.annotate)
			}

			if looks, _ := os.ReadFile(filepath.Join(r.dir, "reads")); tc.wantLooks != 0 && string(looks) != fmt.Sprintf("%d\n", tc.wantLooks) {
				t.Errorf("it looked at the Agent %s times, want %d", looks, tc.wantLooks)
			}

			// Whatever happened, only the quickstart's cluster was touched.
			for _, line := range r.log(t) {
				if strings.HasPrefix(line, "kubectl ") &&
					!strings.HasPrefix(line, "kubectl KUBECONFIG="+r.stateDir+"/kubeconfig --context kind-stub ") {
					t.Errorf("a kubectl call that does not name the quickstart's cluster: %s", line)
				}
			}
			// It applied both objects, with the image it pushed, by digest.
			var applied struct {
				Items []struct {
					Kind string
					Spec struct{ Runtime struct{ Image string } }
				}
			}
			data, err := os.ReadFile(filepath.Join(r.dir, "applied.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &applied); err != nil {
				t.Fatal(err)
			}
			if len(applied.Items) != 2 || applied.Items[0].Kind != "EvalSuite" || applied.Items[1].Spec.Runtime.Image != tryAddress+"/my-agent@"+tryDigest {
				t.Errorf("it applied %s", data)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(r.stateDir, "try.*")); len(leftovers) > 0 {
				t.Errorf("it left %v", leftovers)
			}
			if t.Failed() {
				t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			}
		})
	}
}

// Without a verdict it says what assayd is waiting for, and gives up.
func TestTryScriptGivesUp(t *testing.T) {
	r := newTryRun(t)
	r.writeJSON(t, "agent-1.json", status("", "v1", gateWaiting))
	r.slowClock(t)
	stdout, stderr, code := r.run(t, r.folder)
	if want := "    GatesPassed (EvalAwaitingCard): no card yet\nerror: assayd reached no verdict in 180 seconds."; code != 1 || !strings.Contains(stderr, want) {
		t.Errorf("exit code %d, want 1 and:\n%s\ngot:\n%s%s", code, want, stdout, stderr)
	}
}

// assayd asks a version nothing before its own tools are there. The script
// allows them a moment, and does not wait the three minutes of a slow verdict
// for a tool server that nobody approved.
func TestTryScriptSaysWhyAVersionIsNotAsked(t *testing.T) {
	toolless := status("", "v1", [5]any{"GatesPassed", "False", "EvalWaitingForTools", 5, "no host yet"},
		[5]any{"ToolPolicyApplied", "False", "ToolBackendNotApproved", 5, "nobody approved mcp-tools"})
	const why = "    ToolBackendNotApproved: nobody approved mcp-tools\n" +
		"error: this version has no tools yet, so assayd asked it nothing and it gets no traffic."
	passed := scored(status("v1", "", gatePassed, ready), "v1", "1/1")
	for name, tc := range map[string]struct {
		agents []obj
		slow   bool // each look at the clock takes 50 seconds
		code   int
		want   string
	}{
		"for a moment": {agents: []obj{toolless, toolless, passed}, want: "    I heard Ada\n"},
		"for good":     {agents: []obj{toolless}, slow: true, code: 1, want: why},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			for i, a := range tc.agents {
				r.writeJSON(t, fmt.Sprintf("agent-%d.json", i+1), a)
			}
			if tc.slow {
				r.slowClock(t)
			}
			stdout, stderr, code := r.run(t, r.folder)
			if code != tc.code || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit code %d, want %d and:\n%s\ngot:\n%s%s", code, tc.code, tc.want, stdout, stderr)
			}
			if asked := len(r.asked); (asked == 1) != (tc.code == 0) {
				t.Errorf("it asked the agent %d times", asked)
			}
		})
	}
}

// A version that has just taken over may still be waiting for its tools, so a
// question that needs one has to wait for them; and it is not asked when they
// never come, as an agent without its tools would answer as if nothing were
// missing.
func TestTryScriptWaitsForTheTools(t *testing.T) {
	looks := func(conditions ...[5]any) (agents []obj) {
		for _, c := range conditions {
			agents = append(agents, scored(status("v1", "", gatePassed, ready, c), "v1", "1/1"))
		}
		return agents
	}
	other := [5]any{"CardDrifted", "False", "CardMatches", 5, "the same card"}
	applied := [5]any{"ToolPolicyApplied", "True", "Applied", 5, "one tool"}
	before := [5]any{"ToolPolicyApplied", "True", "Applied", 4, "one tool"}
	// publishes adds the version whose list of tools the gateway has.
	publishes := func(agents []obj, field string, digests ...string) []obj {
		for i, digest := range digests {
			status := agents[i]["status"].(obj)
			status["activeRevisionDigest"] = "v2"
			record := obj{"servingDigest": digest}
			if field == "toolPolicies" {
				status["toolPolicy"], status[field] = obj{"servingDigest": "v2"}, []obj{{"servingDigest": "v2"}, record}
			} else {
				status[field] = record
			}
		}
		return agents
	}
	unapproved := [5]any{"ToolPolicyApplied", "False", "ToolBackendNotApproved", 5, "nobody approved mcp-tools"}
	held := scored(status("v1", "v2", gateFailed, ready), "v2", "0/1", missedAnswer)
	const answered = "    I heard Ada\n"

	for name, tc := range map[string]struct {
		agents  []obj // the first look is the verdict's
		noTools bool
		slow    bool // each look at the clock takes 50 seconds
		code    int
		want    string
		looks   int
	}{
		"they are there":          {agents: looks(applied, applied), want: answered, looks: 2},
		"after a while":           {agents: looks(other, other, unapproved, applied), want: answered, looks: 4},
		"said before this change": {agents: looks(before, before, applied), want: answered, looks: 3},
		// What the cluster says for a moment when a version takes over.
		"those of the version before": {agents: publishes(looks(applied, applied, unapproved, applied), "toolPolicy", "v1", "v1", "v1", "v2"), want: answered, looks: 4},
		"of one of two servers":       {agents: publishes(looks(applied, applied, applied), "toolPolicies", "v1", "v1", "v2"), want: answered, looks: 3},
		"never this version's": {agents: publishes(looks(applied), "toolPolicy", "v1"), slow: true, code: 1, looks: 2,
			want: "    The gateway still has the list of tools of the version before.\nerror: the version passed, but it cannot use its tools"},
		"never": {agents: looks(unapproved), slow: true, code: 1, looks: 2,
			want: "    ToolBackendNotApproved: nobody approved mcp-tools\nerror: the version passed, but it cannot use its tools"},
		"assayd says nothing": {agents: looks(other), slow: true, code: 1, looks: 2,
			want: "    assayd has not said anything about its tools yet.\nerror: the version passed, but it cannot use its tools"},
		"an agent without tools": {agents: looks(other), noTools: true, want: answered, looks: 1},
		// The version that answers is the one before, which has its tools.
		"a held version": {agents: []obj{held}, code: 1, want: answered, looks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			agent := tryAgent()
			if !tc.noTools {
				agent["spec"].(obj)["tools"] = []obj{{"backendRef": obj{"name": "mcp-tools"}}}
			}
			r.objects(t, trySuite("Ada", "Hello, Ada"), agent)
			for i, a := range tc.agents {
				r.writeJSON(t, fmt.Sprintf("agent-%d.json", i+1), a)
			}
			if tc.slow {
				r.slowClock(t)
			}
			stdout, stderr, code := r.run(t, r.folder)
			if code != tc.code || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit code %d, want %d and:\n%s\ngot:\n%s%s", code, tc.code, tc.want, stdout, stderr)
			}
			if asked := len(r.asked); (asked == 1) != (tc.want == answered) {
				t.Errorf("it asked the agent %d times", asked)
			}
			reads, err := os.ReadFile(filepath.Join(r.dir, "reads"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(reads)); got != strconv.Itoa(tc.looks) {
				t.Errorf("it looked at the Agent %s times, want %d", got, tc.looks)
			}
		})
	}
}

// What comes back from the gateway, for each way an agent may answer.
func TestTryScriptAsks(t *testing.T) {
	say := func(status int, body string) []func(http.ResponseWriter) {
		return []func(http.ResponseWriter){func(w http.ResponseWriter) { w.WriteHeader(status); _, _ = io.WriteString(w, body) }}
	}
	const completed = `"task":{"status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":"one"}]},{"parts":[{"data":1},{"text":"two"}]}]}`
	both := `{"supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"http://a:8080/rpc"},
		{"protocolBinding":"HTTP+JSON","protocolVersion":"0.3","url":"http://a:8080/old"},
		{"protocolBinding":"HTTP+JSON","protocolVersion":"1.0","url":"http://a:8080/a2a/"}]}`
	for name, tc := range map[string]struct {
		card     string
		cardPath string
		refusals int
		answers  []func(http.ResponseWriter)

		wantCode int
		want     string
		path     string // where it asked, or empty for nowhere
	}{
		// The gateway answers 401 for a moment after a key is made.
		"the key is not known yet": {refusals: 2, want: "    I heard Ada\n", path: "/message:send"},
		"a task in several parts":  {answers: say(200, "{"+completed+"}"), want: "    one two\n", path: "/message:send"},
		"a message":                {answers: say(200, `{"message":{"parts":[{"text":"hi"}]}}`), want: "    hi\n", path: "/message:send"},
		"an error":                 {answers: say(502, "the agent broke"), wantCode: 1, want: "HTTP 502: the agent broke\nerror: the agent gave no answer", path: "/message:send"},
		// Not with the card, which is what the gateway answered before.
		"no answer":              {answers: []func(http.ResponseWriter){func(http.ResponseWriter) { panic(http.ErrAbortHandler) }}, wantCode: 1, want: "    HTTP 000: \nerror: the agent gave no answer", path: "/message:send"},
		"a task that failed":     {answers: say(200, `{"task":{"status":{"state":"TASK_STATE_FAILED"}}}`), wantCode: 1, want: "TASK_STATE_FAILED", path: "/message:send"},
		"a path of its own":      {card: tryCard("HTTP+JSON", "http://localhost:8080/a2a/"), want: "I heard Ada", path: "/a2a/message:send"},
		"both bindings":          {card: both, want: "I heard Ada", path: "/a2a/message:send"},
		"JSON-RPC":               {card: tryCard("JSONRPC", "http://localhost:8080/rpc/"), answers: say(200, `{"jsonrpc":"2.0","id":"1","result":{`+completed+`}}`), want: "    one two\n", path: "/rpc/"},
		"JSON-RPC at the root":   {card: tryCard("JSONRPC", "http://localhost:8080"), answers: say(200, `{"jsonrpc":"2.0","id":"1","result":{`+completed+`}}`), want: "    one two\n", path: "/"},
		"a JSON-RPC error":       {card: tryCard("JSONRPC", "http://localhost:8080"), answers: say(200, `{"jsonrpc":"2.0","id":"1","error":{"message":"no such method"}}`), wantCode: 1, want: "no such method", path: "/"},
		"a card path of its own": {cardPath: "/card.json", want: "I heard Ada", path: "/message:send"},
		"the card does not load": {card: "<html>", wantCode: 1, want: "HTTP 200: <html>\nerror: could not read the agent's card through the gateway."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			r.answers, r.refusals = tc.answers, tc.refusals
			agent := scored(status("v1", "", gatePassed, ready), "v1", "1/1")
			if tc.card != "" {
				r.card = tc.card
			}
			if tc.cardPath != "" {
				r.cardPath = tc.cardPath
				agent["spec"] = obj{"card": obj{"path": tc.cardPath}}
			}
			r.writeJSON(t, "agent-1.json", agent)
			stdout, stderr, code := r.run(t, r.folder)
			if code != tc.wantCode || !strings.Contains(stdout+stderr, tc.want) {
				t.Errorf("exit code %d, want %d and %q:\n%s%s", code, tc.wantCode, tc.want, stdout, stderr)
			}
			var want []string
			if tc.path != "" {
				want = []string{"POST " + tc.path + " host=my-agent.default.agents.example key=feedface: Ada"}
			}
			if !slices.Equal(r.asked, want) {
				t.Errorf("the gateway was asked %q, want %q", r.asked, want)
			}
		})
	}
}

// The key is made on the first question, and made again when assayd has none:
// it deletes the keys with the last agent.
func TestTryScriptMakesAKey(t *testing.T) {
	for name, tc := range map[string]struct {
		kept, asks bool // a key is kept from before, and assayd still has it
		again      bool // assayd has other keys, so it is known only after a run
	}{
		"the first question":               {},
		"assayd deleted the one there was": {kept: true},
		"the one there was still works":    {kept: true, asks: true},
		"assayd has only other keys now":   {kept: true, again: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			// The page's test compares the output on GitHub too.
			r.env = []string{"GITHUB_ACTIONS=true"}
			keyFile := filepath.Join(r.stateDir, "try-api-key")
			if !tc.kept {
				if err := os.Remove(keyFile); err != nil {
					t.Fatal(err)
				}
			}
			condition := readyNoKey
			if tc.asks || tc.again {
				condition = ready
			}
			r.writeJSON(t, "agent-1.json", scored(status("v1", "", gatePassed, condition), "v1", "1/1"))
			if tc.again {
				r.refusals = 10
				if _, stderr, code := r.run(t, r.folder); code != 1 || !strings.Contains(stderr, "Run this again: it makes a new one.") {
					t.Fatalf("exit code %d, want 1 and what to do:\n%s", code, stderr)
				}
			}
			stdout, stderr, code := r.run(t, r.folder)
			if want := "    passed: 1/1 right\n==> asking it through the gateway: Ada\n    I heard Ada\n"; code != 0 || !strings.HasSuffix(stdout, want) || stderr != "" {
				t.Fatalf("exit code %d, want 0 and:\n%s\ngot:\n%s%s", code, want, stdout, stderr)
			}
			data, err := os.ReadFile(keyFile)
			if err != nil {
				t.Fatal(err)
			}
			if made := string(data) != tryKey; made == tc.asks {
				t.Errorf("it made a key: %v, want %v", made, !tc.asks)
			}
			key := strings.TrimPrefix(string(data), "Authorization: Bearer ")
			if len(r.asked) != 1 || !strings.Contains(r.asked[0], " key="+key+": Ada") {
				t.Errorf("the gateway was asked %q, not once with the key %s", r.asked, key)
			}
			info, err := os.Stat(keyFile)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("the key's file has mode %v", info.Mode())
			}
			if r.ran(t, key) || strings.Contains(stdout, key) {
				t.Error("the key is in the output or in a command's arguments")
			}
		})
	}
}

// Each mistake is named before anything is applied.
func TestTryScriptNamesTheMistake(t *testing.T) {
	remove := func(name string) func(*testing.T, *tryRun) {
		return func(t *testing.T, r *tryRun) {
			if err := os.Remove(filepath.Join(r.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	add := func(name, content string) func(*testing.T, *tryRun) {
		return func(t *testing.T, r *tryRun) { r.write(t, name, content) }
	}
	otherImage, otherGate := tryAgent(), tryAgent()
	otherImage["spec"].(obj)["runtime"] = obj{"image": "me/my-agent:latest"}
	otherGate["spec"].(obj)["gates"] = []obj{{"evalSuiteRef": "another"}}
	deleting := status("v1", "")
	deleting["metadata"].(obj)["deletionTimestamp"] = "2026-01-01T00:00:00Z"

	for name, tc := range map[string]struct {
		args     []string
		prepare  func(*testing.T, *tryRun)
		wantCode int
		want     string
		builds   bool
	}{
		"no folder":           {args: []string{}, wantCode: 2, want: "Usage: "},
		"three arguments":     {args: []string{"a", "b", "c"}, wantCode: 2, want: "Usage: "},
		"no Dockerfile":       {prepare: remove("my-agent/Dockerfile"), want: "/Dockerfile does not exist."},
		"no agent.yaml":       {prepare: remove("my-agent/agent.yaml"), want: "/agent.yaml does not exist."},
		"no quickstart":       {prepare: remove("assayd-quickstart-stub/kubeconfig"), want: "Run it first: make quickstart"},
		"an older quickstart": {prepare: remove("assayd-quickstart-stub/registry-address"), want: "make quickstart-clean, then make quickstart"},
		"Docker is stopped":   {prepare: add("docker-down", "Cannot connect"), want: "Docker does not answer: Cannot connect"},
		"the cluster is down": {prepare: add("cluster-down", "refused"), want: "the quickstart cluster does not answer: refused"},
		"no EvalSuite":        {prepare: func(t *testing.T, r *tryRun) { r.objects(t, tryAgent()) }, want: "must hold one Agent and one EvalSuite."},
		"an image of its own": {prepare: func(t *testing.T, r *tryRun) { r.objects(t, trySuite("a", "b"), otherImage) }, want: "must say 'image: AGENT_IMAGE'"},
		"a gate on another":   {prepare: func(t *testing.T, r *tryRun) { r.objects(t, trySuite("a", "b"), otherGate) }, want: "must name the EvalSuite 'my-agent-suite' in spec.gates."},
		"it does not build":   {prepare: add("build-error", "no such file: app.py\n"), want: "no such file: app.py\nerror: the image did not build.", builds: true},
		"it cannot be pushed": {prepare: add("push-error", "connection refused\n"), want: "connection refused\nerror: could not push", builds: true},
		"it has no digest":    {prepare: add("digests", "ghcr.io/someone/my-agent@sha256:2222\n"), want: "Docker gave no digest", builds: true},
		"it is being deleted": {prepare: func(t *testing.T, r *tryRun) { r.writeJSON(t, "before.json", deleting) }, want: "is still being deleted", builds: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTryRun(t)
			if tc.prepare != nil {
				tc.prepare(t, r)
			}
			if tc.args == nil {
				tc.args = []string{r.folder}
			}
			if tc.wantCode == 0 {
				tc.wantCode = 1
			}
			stdout, stderr, code := r.run(t, tc.args...)
			if code != tc.wantCode || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit code %d, want %d and %q:\n%s%s", code, tc.wantCode, tc.want, stdout, stderr)
			}
			if r.ran(t, "docker") && r.ran(t, " build ") != tc.builds {
				t.Errorf("it built the image: %v, want %v", !tc.builds, tc.builds)
			}
			if r.ran(t, " apply ") {
				t.Error("it applied agent.yaml")
			}
		})
	}
}
