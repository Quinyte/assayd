// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublishedFloorSmoke(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	tools := t.TempDir()
	for _, name := range []string{"release-operator", "release-pin"} {
		buildFloorTool(t, tools, name)
	}
	buildAdmissionClockFixture(t, tools)
	compiled := floorInstallRecipes(t, tools)
	for _, tc := range []struct {
		scenario, diagnostic, receipt, missing string
		step, last, old, replacement           string
		operatorPairs, direct, proxy           int
		admission, unproved                    bool
	}{
		{scenario: "complete", operatorPairs: 3, direct: 5, proxy: 5, admission: true},
		{scenario: "supervised", receipt: "open", operatorPairs: 3, direct: 5, proxy: 5, admission: true},
		{scenario: "broken-receipt", receipt: "broken", operatorPairs: 3, direct: 5, proxy: 5, admission: true, diagnostic: "acknowledge row disposal"},
		{scenario: "missing-path", missing: "path_a", diagnostic: "invalid Path A data"},
		{scenario: "missing-backend", missing: "backend_setup", diagnostic: "invalid backend_setup"},
		{scenario: "missing-auth", missing: "smoke_auth", diagnostic: "invalid smoke_auth"},
		{scenario: "missing-eval", missing: "eval_hold", diagnostic: "invalid eval_hold"},
		{scenario: "wrong-runtime", diagnostic: "verify running operator identity"},
		{scenario: "anonymous-open", operatorPairs: 1, diagnostic: "auth probe none: HTTP 200, want 401"},
		{scenario: "post-wrong-echo", operatorPairs: 1, diagnostic: "eval retained echo"},
		{scenario: "proof-key-forbidden", operatorPairs: 1, diagnostic: "prove key set deletion"},
		{scenario: "proof-pod-unavailable", operatorPairs: 1, diagnostic: "prove client Pod deletion"},
		{scenario: "operator-restarted", operatorPairs: 2, step: "after auth and eval pod", old: `"restartCount":0`, replacement: `"restartCount":1`, diagnostic: "original operator container changed"},
		{scenario: "bad-last-rpc", operatorPairs: 2, direct: 5, diagnostic: "direct MCP delete_everything"},
		{scenario: "backend-refused", operatorPairs: 3, direct: 5, diagnostic: "Backend server dry run"},
		{scenario: "wrong-denial-id", operatorPairs: 3, direct: 5, proxy: 5, diagnostic: "delete_everything"},
		{scenario: "post-proxy-pod-replaced", operatorPairs: 3, direct: 5, proxy: 5, diagnostic: "post-proxy: fixture Pod identity changed"},
		{scenario: "operator-replaced", operatorPairs: 3, direct: 5, proxy: 5, admission: true, step: "initial pod", old: `"uid":"pod-1"`, replacement: `"uid":"foreign"`, diagnostic: "original operator Pod changed"},
		{scenario: "wrong-dry-run", operatorPairs: 3, direct: 5, proxy: 5, admission: true, step: "matching dry run", old: "a3 fixture Deployment refusal", replacement: admissionSecret, diagnostic: "matching dry run"},
		{scenario: "no-named-retry", operatorPairs: 3, direct: 5, proxy: 5, admission: true, step: "refusal 30 logs", last: "refusal 30 after pod", replacement: "unrelated then read failure", diagnostic: "read refusal evidence failed"},
		{scenario: "replaced-refused", operatorPairs: 3, direct: 5, proxy: 5, admission: true, step: "recovery status", last: "recovery after pod", old: `"uid":"refused-uid"`, replacement: `"uid":"foreign"`, diagnostic: "unexpected Agent identity or generation"},
		{scenario: "cancel-admission", operatorPairs: 3, direct: 5, proxy: 5, admission: true, receipt: "open", step: "refusal 1 status", replacement: "cancel", diagnostic: "context canceled"},
		{scenario: "cancel-disposal", operatorPairs: 3, direct: 5, proxy: 5, admission: true, receipt: "open", diagnostic: "context canceled"},
		{scenario: "cleanup-label-error", operatorPairs: 3, direct: 5, proxy: 5, admission: true, receipt: "open", unproved: true, diagnostic: "verify cleanup of owned kind cluster"},
		{scenario: "cleanup-id-present", operatorPairs: 3, direct: 5, proxy: 5, admission: true, receipt: "open", unproved: true, diagnostic: "verify absence of owned kind node"},
		{scenario: "early-id-residue", unproved: true, receipt: "open", diagnostic: "verify absence of owned kind node"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.scenario)
			dir, archive := floorInstallHandoff(t, fixture, tc.scenario, func(m map[string]any) {
				m["path_a"], m["backend_setup"], m["smoke_auth"], m["eval_hold"] = compiled.PathA, compiled.BackendSetup, compiled.SmokeAuth, compiled.EvalHold
				delete(m, tc.missing)
			})
			floorInstallStubs(t, fixture, tc.scenario)
			mcpProxyStubs(t, fixture)
			dep, pod := admissionOperatorFixtures(t, fixture)
			baseline, held, _ := floorEvalAgents(t, compiled)
			applied := held.DeepCopy()
			applied.Status = baseline.Status
			for file, agent := range map[string]any{"baseline": baseline, "apply-response": applied, "held": held, "after-probe": held} {
				data, err := json.Marshal(agent)
				if err != nil {
					t.Fatal(err)
				}
				writeFloorFile(t, filepath.Join(fixture, file+".json"), data, 0o600)
			}
			calls, checkpoints := floorSmokeTranscript(dep, pod, tc.operatorPairs, tc.admission)
			if tc.step != "" {
				last := tc.last
				if last == "" {
					last = tc.step
				}
				calls = mutateAdmissionTranscript(t, calls, tc.step, last, tc.old, tc.replacement)
			}
			server := &admissionTranscriptServer{t: t, fixture: fixture, calls: calls, child: make(chan *os.Process, 1)}
			var requests atomic.Int32
			endpoint, creds := admissionTestTLS(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if mark, ok := checkpoints[int(requests.Add(1))-1]; ok {
					mark(t, floorSmokeCalls(t, fixture))
				}
				server.ServeHTTP(w, req)
			}))
			floorSmokeToolStubs(t, fixture, endpoint, creds)

			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(tools, "release-floor"), "floor-smoke", dir, checkout, socket)
			cmd.Env = []string{"PATH=" + fixture + string(os.PathListSeparator) + tools, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker,
				"HTTPS_PROXY=http://127.0.0.1:1", "GH_TOKEN=" + admissionSecret, "KUBECONFIG=/ambient", "DOCKER_AUTH_CONFIG=private", "GIT_CONFIG_GLOBAL=/dev/null"}
			var ackRead, ackWrite *os.File
			if tc.receipt != "" {
				var err error
				ackRead, ackWrite, err = os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = ackRead.Close(); _ = ackWrite.Close() }()
				if tc.receipt == "broken" {
					_ = ackRead.Close()
				}
				cmd.ExtraFiles = []*os.File{ackWrite}
				cmd.Env = append(cmd.Env, "ASSAYD_FLOOR_DISPOSAL_FD=3")
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			server.child <- cmd.Process
			if ackWrite != nil {
				_ = ackWrite.Close()
			}
			err := cmd.Wait()
			if tc.diagnostic == "" {
				if err != nil || stderr.Len() != 0 || !strings.HasSuffix(stdout.String(), "PASS a3:floor-smoke\n") || strings.Count(stdout.String(), "PASS a3:") != 1 {
					t.Fatalf("expected one standalone floor-smoke verdict: %v, stdout=%q stderr=%q", err, &stdout, &stderr)
				}
				for _, proof := range []string{"none=401 allowed=200 wrong_group=403; echo TASK_STATE_COMPLETED: echo: hello", "phase=Held keyed=200->200 echo: hello", "delete_everything=400 (JSON-RPC -32602 unknown resource)",
					"stable status for 1m0s", "both admission objects absent", "same Agent recovered with Available Deployment", "original node absent after cleanup"} {
					if !strings.Contains(stdout.String(), proof) {
						t.Errorf("floor-smoke evidence missing %q", proof)
					}
				}
			} else if err == nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.diagnostic) || ctx.Err() != nil {
				t.Fatalf("expected %q with no stdout: %v stdout=%q stderr=%q", tc.diagnostic, err, &stdout, &stderr)
			}
			trace := floorSmokeCalls(t, fixture)
			for _, private := range []string{floorBackendToken, admissionSecret, "private-binding-333", "private-child-output", "unexpected-child-data",
				"assayd-smoke:", "assayd-mcp:", "containerd://", "reconcileID", "futureStatus", "TASK_STATE_COMPLETED\""} {
				if strings.Contains(stdout.String()+stderr.String()+trace, private) {
					t.Errorf("private value escaped: %q", private)
				}
			}
			public := strings.NewReplacer(baseline.Status.ActiveRevisionDigest, "active revision", held.Status.CandidateRevisionDigest, "candidate revision", strings.Repeat("a", 64), "owned node ID").Replace(stdout.String() + stderr.String())
			checkFloorAuthPrivacy(t, fixture, trace, []byte(public))
			server.checkComplete()
			if tc.missing != "" {
				if trace != "" {
					t.Fatal("invalid handoff reached tools")
				}
				return
			}
			if tc.scenario == "early-id-residue" {
				if strings.Contains(trace, "\tinstall\tassayd\t") {
					t.Fatal("invalid kubeconfig reached install")
				}
			} else if strings.Count(trace, "\tinstall\tassayd\t"+archive+"\t") != 1 || strings.Count(trace, "\tinstall\tassayd\t") != 1 {
				t.Fatal("expected exactly one verified-archive install")
			}
			const direct, proxy = "\texec\t-i\tpod/assayd-mcp-direct\t", "\texec\t-i\tpod/assayd-mcp-proxy\t"
			if strings.Count(trace, "kind\tcreate\tcluster\t") != 1 || strings.Count(trace, direct) != tc.direct || strings.Count(trace, proxy) != tc.proxy {
				t.Fatal("unexpected cluster creation or RPC counts")
			}
			checkAdmissionToolCalls(t, fixture, archive, map[string]string{"early-id-residue": "public-config-id-residue"}[tc.scenario])
			if tc.diagnostic == "" {
				checkFloorSmokeWitness(t, fixture, trace, compiled)
			}
			if tc.receipt == "open" {
				want := "disposed\n"
				if tc.unproved {
					want = ""
				}
				if got, err := io.ReadAll(ackRead); err != nil || string(got) != want {
					t.Errorf("receipt got %q (%v), want %q", got, err, want)
				}
			}
			entries, err := os.ReadDir(scratch)
			keep := tc.receipt != "" || tc.unproved
			if err != nil || keep && len(entries) != 1 || !keep && len(entries) != 0 {
				t.Fatalf("wrong scratch custody: keep=%v entries=%v err=%v", keep, entries, err)
			}
			if keep && !strings.HasPrefix(string(readMCPTestFile(t, filepath.Join(scratch, entries[0].Name(), "owner-token"))), "a3-floor-") {
				t.Fatal("lost owned marker")
			}
		})
	}
}

func floorSmokeCalls(t *testing.T, fixture string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func floorSmokeTranscript(dep, pod string, pairs int, admission bool) ([]floorAdmissionExchange, map[int]func(*testing.T, string)) {
	var calls []floorAdmissionExchange
	marks := map[int]func(*testing.T, string){}
	ops := floorAdmissionTranscript(dep, pod)
	brackets := []struct{ step, sent, notYet string }{
		{"before auth", "\tget\t-o\tjson\tnodes\ta3-node\t", "\tcreate\tnamespace\tdemo\t"},
		{"after auth and eval", "\twait\tpod/assayd-auth-probe\t--for=delete\t", "\timages\timport\t"},
		{"after direct", "\texec\t-i\tpod/assayd-mcp-direct\t", "\tget\tconfigmap\tassayd-tool-attestation\t"},
	}
	for _, b := range brackets[:pairs] {
		marks[len(calls)] = func(t *testing.T, trace string) {
			if !strings.Contains(trace, b.sent) || strings.Contains(trace, b.notYet) {
				t.Errorf("%s: wrong CLI/API interleave", b.step)
			}
		}
		for _, op := range ops[:2] {
			op.step = strings.Replace(op.step, "initial", b.step, 1)
			calls = append(calls, op)
		}
	}
	if admission {
		marks[len(calls)] = func(t *testing.T, trace string) {
			lastProxy := strings.LastIndex(trace, "\texec\t-i\tpod/assayd-mcp-proxy\t")
			if lastProxy < 0 || !strings.Contains(trace[lastProxy:], "\tget\tendpointslices.discovery.k8s.io\t") || strings.Contains(trace, "docker\tcontainer\trm\t") {
				t.Error("admission began before the completed post-proxy bracket")
			}
		}
		calls = append(calls, ops...)
	}
	return calls, marks
}

func floorSmokeToolStubs(t *testing.T, fixture, endpoint string, creds [3]string) {
	t.Helper()
	installFloorAuthStub(t, fixture, floorEvalCases, "600")
	for _, name := range []string{"helm", "kind", "kubectl", "docker"} {
		path := filepath.Join(fixture, name)
		stub := string(readMCPTestFile(t, path))
		stub = strings.NewReplacer("127.0.0.1:12345", endpoint, "Y2E=", creds[0], "Y2VydA==", creds[1], "a2V5", creds[2]).Replace(stub)
		stub = strings.Replace(stub, `    : > "$fixture/owned"
    if [[ "$scenario" == cancel-create ]]`, `    if [[ "$scenario" == early-id-residue ]]; then /bin/chmod 0644 "$KUBECONFIG"; fi
    : > "$fixture/owned"
    if [[ "$scenario" == cancel-create ]]`, 1)
		stub = strings.Replace(stub, `== cleanup-id-present ||`, `== cleanup-id-present || "$scenario" == early-id-residue ||`, 1)
		stub = strings.Replace(stub, `'kubectl '*' -n demo create namespace demo') : ;;`, `'kubectl '*' -n demo create namespace demo') exit 69 ;;`, 1)
		stub = strings.Replace(stub, `    if [[ ! -f "$fixture/suite-create" ]]; then
      /bin/cat > "$fixture/suite-create"; proxy suite
    else
      /bin/cat > "$fixture/agent-create"; proxy agent-create
    fi ;;`, `    [[ -f "$fixture/auth-fixtures" && ! -f "$fixture/agent-create" ]] || exit 69
    /bin/cat > "$fixture/agent-create"; proxy agent-create ;;`, 1)
		stub = strings.ReplaceAll(stub, `"username":"admin","groups":["kubeadm:cluster-admins"]`, `"username":"floor-admin@example.org","groups":["kubeadm:cluster-admins"]`)
		stub = strings.Replace(stub, `    /bin/cp "$9" "$fixture/used-values"`, `    [[ ! -e "$fixture/used-values" ]] || exit 69
    /bin/cp "$9" "$fixture/used-values"`, 1)
		stub = strings.ReplaceAll(stub, "discovered-assayd", "assayd")
		writeFloorFile(t, path, []byte(stub), 0o700)
	}
}

func checkFloorSmokeWitness(t *testing.T, fixture, trace string, compiled compiledFloorRecipes) {
	t.Helper()
	const readEcho = "\tget\tagents.assayd.dev\techo\t-o\tjson\t"
	const callEcho = "\texec\t-i\tassayd-auth-probe\t"
	rest := trace
	for _, stage := range []string{callEcho, callEcho, callEcho, readEcho, callEcho, "\tapply\t-f\t-\t-o\tjson\t", readEcho, callEcho, readEcho,
		"\tdelete\tconfigmap/demo-api-keys\t", "\twait\tconfigmap/demo-api-keys\t--for=delete\t", "\tdelete\tpod/assayd-auth-probe\t", "\twait\tpod/assayd-auth-probe\t--for=delete\t",
		"\timages\timport\t", "\texec\t-i\tpod/assayd-mcp-direct\t", "\tcreate\t--dry-run=server\t", "\t-n\tdemo\tcreate\t-f\t-\t-o\tjson\t", "\texec\t-i\tpod/assayd-mcp-proxy\t"} {
		var found bool
		_, rest, found = strings.Cut(rest, stage)
		if !found {
			t.Fatalf("missing ordered smoke stage %q", stage)
		}
	}
	checkFloorAuthWrites(t, fixture, compiled.SmokeAuth)
	var values, want map[string]any
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "used-values")), &values) != nil ||
		json.Unmarshal([]byte(`{"apiKeyWriters":{"groups":["system:masters","kubeadm:cluster-admins"]},"backendWriters":{"users":["floor-admin@example.org"],"groups":[]}}`), &want) != nil ||
		!reflect.DeepEqual(values["admission"], want) || values["image"] != nil {
		t.Fatal("unexpected install writer or image overrides")
	}
	for _, item := range []struct{ file, want string }{
		{"auth-responses", "none:401\nallowed:200\nwrong_group:403\nallowed:200\nallowed:200\n"},
		{"rpc-calls", "initialize \nnotifications/initialized \ntools/list \ntools/call echo_text\ntools/call delete_everything\n"},
		{"proxy-rpcs", "initialize \nnotifications/initialized \ntools/list \ntools/call echo_text\ntools/call delete_everything\n"},
	} {
		if string(readMCPTestFile(t, filepath.Join(fixture, item.file))) != item.want {
			t.Errorf("wrong wire sequence in %s", item.file)
		}
	}
	backend := readMCPTestFile(t, filepath.Join(fixture, "backend-create"))
	if !bytes.Equal(readMCPTestFile(t, filepath.Join(fixture, "backend-dry")), backend) || !bytes.Contains(backend, []byte(floorBackendToken)) ||
		strings.Count(trace, "\tcreate\tnamespace\tdemo\t") != 1 || strings.Count(trace, "\t-n\tdemo\tcreate\t-f\t-\t-o\tjson\t") != 1 ||
		strings.Count(trace, "\tget\tconfigmap\tassayd-tool-attestation\t-o\tjson\t") != 1 || strings.Count(trace, "\tdelete\t") != 2 || strings.Contains(trace, "\tlogs\t") {
		t.Fatal("unexpected fixture write, attestation read, cleanup, or log replay")
	}
	var agent struct {
		Kind     string
		Metadata struct{ Name, Namespace string }
		Spec     json.RawMessage
	}
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "agent-create")), &agent) != nil ||
		agent.Kind != "Agent" || agent.Metadata.Name != "release-mcp" || agent.Metadata.Namespace != "demo" || !sameAdmissionJSON(agent.Spec, proxyAgentSpec) {
		t.Fatal("MCP must write the distinct reviewed gated Agent using the original suite")
	}
	var key struct {
		Kind     string
		Metadata struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Data map[string]string
	}
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "mcp-keys")), &key) != nil || key.Kind != "ConfigMap" ||
		key.Metadata.Name != "assayd-mcp-ready-keys" || key.Metadata.Namespace != "assayd-run-demo" || key.Metadata.Labels["assayd.dev/api-keys"] != "true" ||
		len(key.Data) != 1 || !regexp.MustCompile(`^\{"keyHash":"sha256:[a-f0-9]{64}","metadata":\{"group":"demo"\}\}$`).MatchString(key.Data["unused"]) {
		t.Fatal("MCP must use a distinct hash-only readiness source")
	}
}
