// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestPublishedFloorAdmissionRejectsUnverifiedHandoff(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	for _, tc := range []struct{ fault, diagnostic string }{
		{"archive-swap", "archive SHA-256 mismatch"},
		{"recipe-wrong-archive", "install recipe"},
		{"wrong-path-a", "Path A"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, tc.fault, func(handoff map[string]any) {
				if tc.fault == "wrong-path-a" {
					delete(handoff, "path_a")
				}
			})
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "release-operator"} {
				writeFloorFile(t, filepath.Join(fixture, tool), []byte("#!/bin/bash\nprintf called >> \"${0%/*}/called\"\nexit 99\n"), 0o700)
			}
			cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "release-floor"), "floor-admission", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+fixture)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if out, err := cmd.Output(); err == nil || len(out) != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("expected %q without stdout: %v\n%s\n%s", tc.diagnostic, err, out, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(fixture, "called")); !os.IsNotExist(err) {
				t.Fatalf("invalid handoff reached a tool: %v", err)
			}
		})
	}
}

const (
	admissionOps    = "/api/v1/namespaces/assayd-system/pods/operator-ready"
	admissionOpDep  = "/apis/apps/v1/namespaces/assayd-system/deployments/assayd-agent-operator"
	admissionNS     = "/api/v1/namespaces/a3-refusal"
	admissionRun    = "/api/v1/namespaces/assayd-run-a3-refusal"
	admissionCM     = "/api/v1/namespaces/assayd-system/configmaps/assayd-run-binding-assayd-run-a3-refusal"
	admissionAgents = "/apis/assayd.dev/v1alpha1/namespaces/a3-refusal/agents"
	admissionDeps   = "/apis/apps/v1/namespaces/assayd-run-a3-refusal/deployments"
	admissionVAPs   = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicies"
	admissionVAPBs  = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicybindings"
	admissionVAP    = admissionVAPs + "/a3-workload-refusal"
	admissionVAPB   = admissionVAPBs + "/a3-workload-refusal-binding"
	admissionDigest = "a13579bdf01234567890a13579bdf01234567890a13579bdf01234567890abcd"
	admissionImage  = "ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21"
	admissionSecret = "unreportable-floor-admission-content"
)

const (
	admissionSourceJSON = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"a3-refusal","uid":"source-111","resourceVersion":"22"},"status":{"phase":"Active"}}`
	admissionRunJSON    = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"assayd-run-a3-refusal","uid":"run-222","resourceVersion":"23","labels":{"kubernetes.io/metadata.name":"assayd-run-a3-refusal"},"annotations":{"assayd.dev/binding-nonce":"private-binding-333"}},"status":{"phase":"Active"}}`
	admissionBoundJSON  = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"assayd-system","name":"assayd-run-binding-assayd-run-a3-refusal","uid":"binding-333","resourceVersion":"24"},"data":{"schemaVersion":"1","state":"Bound","sourceNamespace":"a3-refusal","sourceNamespaceUID":"source-111","runNamespace":"assayd-run-a3-refusal","runNamespaceUID":"run-222","nonce":"private-binding-333"}}`
	admissionReady      = `{"phase":"Ready","observedGeneration":1,"activeRevision":"a13579bdf0","activeRevisionDigest":"` + admissionDigest + `","conditions":[{"type":"Ready","status":"True","observedGeneration":1,"reason":"Available"}]}`
	admissionRefused    = `{"phase":"Degraded","observedGeneration":1,"conditions":[{"type":"Ready","status":"False","observedGeneration":1,"reason":"WorkloadRejected","message":"the Deployment create for revision a13579bdf0 was refused by the API server; the operator logs carry the error with its reason and HTTP code"},{"type":"Degraded","status":"True","observedGeneration":1,"reason":"WorkloadRejected","message":"the Deployment create for revision a13579bdf0 was refused by the API server; the operator logs carry the error with its reason and HTTP code"}],"futureStatus":{"value":9007199254740993}}`
	admissionVAPSpec    = `{"failurePolicy":"Fail","matchConstraints":{"matchPolicy":"Exact","namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"assayd-run-a3-refusal"}},"objectSelector":{"matchLabels":{"assayd.dev/agent":"refused"}},"resourceRules":[{"operations":["CREATE"],"apiGroups":["apps"],"apiVersions":["v1"],"resources":["deployments"],"scope":"Namespaced"}]},"validations":[{"expression":"false","message":"a3 fixture Deployment refusal","reason":"Forbidden"}]}`
	admissionVAPBSpec   = `{"policyName":"a3-workload-refusal","validationActions":["Deny"]}`
	admissionCause      = "ValidatingAdmissionPolicy 'a3-workload-refusal' with binding 'a3-workload-refusal-binding' denied request: a3 fixture Deployment refusal"
)

type floorAdmissionExchange struct {
	step, method, path, media string
	response, request         string
	code                      int
}

// The transcript is independent of the implementation. In particular the
// log lower bound is learned only from the pre-create read, each observation
// has both bookends, and neither delete can precede the stable retry.
func floorAdmissionTranscript(dep, pod string) []floorAdmissionExchange {
	var calls []floorAdmissionExchange
	add := func(step, method, path string, code int, response, request string) {
		calls = append(calls, floorAdmissionExchange{step: step, method: method, path: path, media: "application/json", code: code, response: response, request: request})
	}
	get := func(step, path, response string) { add(step, "GET", path, 200, response, "") }
	op := func(step string) {
		get(step+" deployment", admissionOpDep, dep)
		get(step+" pod", admissionOps, pod)
	}
	bound := func(step string) {
		get(step+" source", admissionNS, admissionSourceJSON)
		get(step+" run", admissionRun, admissionRunJSON)
		get(step+" witness", admissionCM, admissionBoundJSON)
	}
	policy := func(step string) {
		get(step+" binding", admissionVAPB, admissionObject("binding", true))
		get(step+" policy", admissionVAP, admissionObject("policy", true))
	}
	agent := func(step, name string) {
		add(step, "POST", admissionAgents, 201, admissionAgent(name, "30", "{}"), admissionAgent(name, "", ""))
	}
	log := func(step, contents string) {
		calls = append(calls, floorAdmissionExchange{step: step, method: "GET", path: admissionOps + "/log", media: "text/plain", code: 200, response: contents})
	}
	op("initial")
	add("create source", "POST", "/api/v1/namespaces", 201, admissionSourceJSON, `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"a3-refusal"}}`)
	get("created source", admissionNS, admissionSourceJSON)
	agent("create sibling", "healthy")
	get("healthy status", admissionAgents+"/healthy", admissionAgent("healthy", "31", admissionReady))
	get("original run", admissionRun, admissionRunJSON)
	get("healthy available", admissionDeps+"/healthy-a13579bdf0", admissionDeployment("healthy"))
	bound("initial witness")
	op("before policy")
	bound("setup")
	add("create policy", "POST", admissionVAPs, 201, admissionObject("policy", true), admissionObject("policy", false))
	add("create binding", "POST", admissionVAPBs, 201, admissionObject("binding", true), admissionObject("binding", false))
	probe := admissionDryRun("refused", true)
	add("matching dry run", "POST", admissionDeps+"?dryRun=All", 403, admissionDryRefusal(), probe)
	add("nonmatching dry run", "POST", admissionDeps+"?dryRun=All", 201, admissionDryRun("healthy", false), admissionDryRun("healthy", true))
	bound("controls")
	policy("controls")
	op("before initial log")
	log("initial log", `{"msg":"`+admissionSecret+`"}`+"\n")
	op("after initial log")
	bound("before refused create")
	agent("create refused", "refused")
	for n := range 31 {
		step := fmt.Sprintf("refusal %d", n)
		op(step + " before")
		get(step+" status", admissionAgents+"/refused", admissionAgent("refused", "100", admissionRefused))
		get(step+" deployments", admissionDeps, admissionDeployments(false))
		// The first log includes an unrelated record. The distinct second
		// refusal is first visible at the last poll, not in the baseline.
		contents := "first"
		if n == 30 {
			contents = "retry"
		}
		log(step+" logs", contents)
		bound(step)
		op(step + " after")
	}
	op("before lift")
	bound("lift")
	policy("lift")
	for _, typ := range []string{"binding", "policy"} {
		path, resource, name, uid := admissionType(typ)
		add("delete "+typ, "DELETE", path, 200, fmt.Sprintf(`{"apiVersion":"v1","kind":"Status","status":"Success","details":{"name":%q,"group":"admissionregistration.k8s.io","kind":%q,"uid":%q}}`, name, resource, uid),
			fmt.Sprintf(`{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":%q,"resourceVersion":"59"}}`, uid))
	}
	for _, typ := range []string{"binding", "policy"} {
		path, resource, name, _ := admissionType(typ)
		message := fmt.Sprintf(`%s.admissionregistration.k8s.io %q not found`, resource, name)
		add("absent "+typ, "GET", path, 404, fmt.Sprintf(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"message":%q,"details":{"name":%q,"group":"admissionregistration.k8s.io","kind":%q}}`, message, name, resource), "")
	}
	op("recovery before")
	get("recovery status", admissionAgents+"/refused", admissionAgent("refused", "101", admissionReady))
	get("recovery deployments", admissionDeps, admissionDeployments(true))
	bound("recovery")
	op("recovery after")
	return calls
}

func admissionAgent(name, rv, status string) string {
	meta := fmt.Sprintf(`{"name":%q,"namespace":"a3-refusal"`, name)
	if rv != "" {
		meta += fmt.Sprintf(`,"uid":%q,"resourceVersion":%q,"generation":1`, name+"-uid", rv)
	}
	out := fmt.Sprintf(`{"apiVersion":"assayd.dev/v1alpha1","kind":"Agent","metadata":%s},"spec":{"runtime":{"image":%q,"env":[{"name":"AGENT_NAME","value":%q}]},"expose":{"a2a":{"auth":"none"}}}`, meta, admissionImage, name)
	if status != "" {
		out += `,"status":` + status
	}
	return out + "}"
}

func admissionDeployment(name string) string {
	return fmt.Sprintf(`{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":%q,"namespace":"assayd-run-a3-refusal","uid":%q,"resourceVersion":"89","generation":2,"labels":{"assayd.dev/agent":%q,"assayd.dev/agent-uid":%q,"assayd.dev/agent-namespace":"a3-refusal","assayd.dev/revision":"a13579bdf0"},"annotations":{"assayd.dev/revision-digest":%q}},"status":{"observedGeneration":2,"availableReplicas":1,"conditions":[{"type":"Available","status":"True"}]}}`, name+"-a13579bdf0", name+"-deployment-uid", name, name+"-uid", admissionDigest)
}

func admissionDeployments(recovered bool) string {
	items := admissionDeployment("healthy")
	if recovered {
		items += "," + admissionDeployment("refused")
	}
	return `{"kind":"DeploymentList","apiVersion":"apps/v1","metadata":{"resourceVersion":"91"},"items":[` + items + `]}`
}

func admissionType(typ string) (path, resource, name, uid string) {
	if typ == "binding" {
		return admissionVAPB, "validatingadmissionpolicybindings", "a3-workload-refusal-binding", "fixture-vapb-uid"
	}
	return admissionVAP, "validatingadmissionpolicies", "a3-workload-refusal", "fixture-vap-uid"
}

func admissionObject(typ string, receipt bool) string {
	_, _, name, uid := admissionType(typ)
	kind, spec := "ValidatingAdmissionPolicy", admissionVAPSpec
	if typ == "binding" {
		kind, spec = "ValidatingAdmissionPolicyBinding", admissionVAPBSpec
	}
	metadata := fmt.Sprintf(`{"name":%q`, name)
	if receipt {
		metadata += fmt.Sprintf(`,"uid":%q,"resourceVersion":"59","generation":1`, uid)
	}
	return fmt.Sprintf(`{"apiVersion":"admissionregistration.k8s.io/v1","kind":%q,"metadata":%s},"spec":%s}`, kind, metadata, spec)
}

func admissionDryRun(label string, request bool) string {
	meta := ""
	if !request {
		meta = `,"uid":"c5dbfc01-e541-400f-968b-4c030492b6f9","generation":1,"creationTimestamp":"2026-12-14T01:02:03Z"`
	}
	return fmt.Sprintf(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"a3-admission-probe","namespace":"assayd-run-a3-refusal","labels":{"assayd.dev/agent":%q}%s},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"a3-admission-probe"}},"template":{"metadata":{"labels":{"app":"a3-admission-probe"}},"spec":{"containers":[{"name":"probe","image":%q}]}}}}`, label, meta, admissionImage)
}

func admissionDryRefusal() string {
	message := `deployments.apps "a3-admission-probe" is forbidden: ` + admissionCause
	return fmt.Sprintf(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403,"message":%q,"details":{"name":"a3-admission-probe","group":"apps","kind":"deployments","causes":[{"message":%q}]}}`, message, admissionCause)
}

func admissionLog(at time.Time, id string) string {
	detail := `deployments.apps "refused-a13579bdf0" is forbidden: ` + admissionCause
	return fmt.Sprintf(`{"level":"info","ts":%q,"msg":"workload write refused by API server","kind":"Deployment","controllerGroup":"assayd.dev","controllerKind":"Agent","namespace":"a3-refusal","name":"refused","reconcileID":%q,"revision":"a13579bdf0","verb":"create","reason":"Forbidden","code":403,"error":%q}`+"\n", at.Format(time.RFC3339), id, detail)
}

func TestPublishedFloorAdmissionComposition(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-operator")
	buildAdmissionClockFixture(t, bin)
	for _, tc := range []struct {
		name, step, last, old, replacement, diagnostic string
		cleanup, supervise                             string
	}{
		{name: "complete"},
		{name: "supervised complete", supervise: "receipt"},
		{name: "unproved receipt", supervise: "broken", diagnostic: "acknowledge row disposal"},
		{name: "wrong source", step: "created source", old: "source-111", replacement: "foreign", diagnostic: "source Namespace identity"},
		{name: "run replaced", step: "setup run", old: "run-222", replacement: "foreign", diagnostic: "run Namespace identity"},
		{name: "wrong bound owner", step: "initial witness witness", old: `"sourceNamespaceUID":"source-111"`, replacement: `"sourceNamespaceUID":"foreign"`, diagnostic: "unexpected run Namespace binding"},
		{name: "wrong bound nonce", step: "initial witness witness", old: `"nonce":"private-binding-333"`, replacement: `"nonce":"foreign"`, diagnostic: "unexpected run Namespace binding"},
		{name: "witness replaced before policy", step: "setup witness", old: `"uid":"binding-333"`, replacement: `"uid":"foreign"`, diagnostic: "binding changed before admission setup"},
		{name: "not available sibling", step: "healthy available", old: `"availableReplicas":1`, replacement: `"availableReplicas":0`, diagnostic: "no current Available healthy sibling workload"},
		{name: "sibling replaced", step: "healthy status", old: `"uid":"healthy-uid"`, replacement: `"uid":"different-uid"`, diagnostic: "healthy sibling identity or generation changed"},
		{name: "wrong dry-run denial", step: "matching dry run", old: "a3 fixture Deployment refusal", replacement: admissionSecret, diagnostic: "matching dry run"},
		{name: "wrong dry-run control", step: "nonmatching dry run", old: `"generation":1`, replacement: `"generation":2`, diagnostic: "nonmatching dry run"},
		{name: "operator replaced before writes", step: "initial pod", old: `"uid":"pod-1"`, replacement: `"uid":"foreign"`, diagnostic: "original operator Pod changed"},
		{name: "operator rollout after controls", step: "before initial log deployment", old: `"generation":1`, replacement: `"generation":2`, diagnostic: "original operator Deployment changed"},
		{name: "preexisting refusal", step: "initial log", replacement: "first", diagnostic: "named refusal already logged"},
		{name: "operator replaced across pre-create log", step: "after initial log pod", old: `"ready":true`, replacement: `"ready":false`, diagnostic: "original operator container changed"},
		{name: "different named operator owner", step: "initial pod", old: `"uid":"rs-1"`, replacement: `"uid":"foreign"`, diagnostic: "original operator ReplicaSet ownership changed"},
		{name: "operator restarted during stable window", step: "refusal 3 after pod", old: `"restartCount":0`, replacement: `"restartCount":1`, diagnostic: "read refusal evidence failed"},
		{name: "original container replaced across log", step: "refusal 1 after pod", old: "containerd://" + strings.Repeat("c", 64), replacement: "containerd://" + strings.Repeat("d", 64), diagnostic: "read refusal evidence failed"},
		{name: "operator start changed during recovery", step: "recovery after pod", old: "2026-12-14T01:00:00Z", replacement: "2026-12-14T01:00:01Z", diagnostic: "read refusal recovery evidence failed"},
		{name: "run replaced during refusal", step: "refusal 2 run", old: "run-222", replacement: "foreign", diagnostic: "read refusal evidence failed"},
		{name: "witness replaced during recovery", step: "recovery witness", old: `"uid":"binding-333"`, replacement: `"uid":"foreign"`, diagnostic: "read refusal recovery evidence failed"},
		{name: "runtime image identity changed", step: "refusal 2 before pod", old: "sha256:" + strings.Repeat("b", 64), replacement: "sha256:" + strings.Repeat("a", 64), diagnostic: "read refusal evidence failed"},
		{name: "refused create did not prove generation", step: "create refused", old: `"generation":1`, replacement: `"generation":2`, diagnostic: "invalid refused Agent create identity or fixture"},
		{name: "truncated logs", step: "refusal 0 logs", last: "refusal 0 after pod", replacement: "truncated", diagnostic: "refusal log exceeds the limit or is incomplete"},
		{name: "unrelated retry logs", step: "refusal 30 logs", last: "refusal 30 after pod", replacement: "unrelated then read failure", diagnostic: "read refusal evidence failed"},
		{name: "log error is private", step: "refusal 0 logs", replacement: "oversized", diagnostic: "read refusal evidence failed"},
		{name: "malformed status", step: "refusal 0 status", last: "refusal 0 after pod", old: admissionRefused, replacement: `["` + admissionSecret + `"]`, diagnostic: "invalid Agent status"},
		{name: "status changed", step: "refusal 3 status", last: "refusal 3 after pod", old: "9007199254740993", replacement: "9007199254740994", diagnostic: "Agent changed during observation"},
		{name: "resource version changed", step: "refusal 3 status", last: "refusal 3 after pod", old: `"resourceVersion":"100"`, replacement: `"resourceVersion":"102"`, diagnostic: "Agent changed during observation"},
		{name: "continued Deployment list", step: "refusal 0 deployments", last: "refusal 0 after pod", old: `"resourceVersion":"91"`, replacement: `"resourceVersion":"91","continue":"private-page"`, diagnostic: "invalid Deployment list"},
		{name: "foreign binding at lift", step: "lift binding", old: "fixture-vapb-uid", replacement: "foreign", diagnostic: "remove refusal policy and binding failed"},
		{name: "failed delete", step: "delete binding", old: `"status":"Success"`, replacement: `"status":"Failure"`, diagnostic: "remove refusal policy and binding failed"},
		{name: "unproved binding absence", step: "absent binding", old: "a3-workload-refusal-binding", replacement: "foreign", diagnostic: "remove refusal policy and binding failed"},
		{name: "unproved policy absence", step: "absent policy", old: "a3-workload-refusal", replacement: "foreign", diagnostic: "remove refusal policy and binding failed"},
		{name: "replaced Agent during recovery", step: "recovery status", last: "recovery after pod", old: `"uid":"refused-uid"`, replacement: `"uid":"foreign"`, diagnostic: "unexpected Agent identity or generation"},
		{name: "unproved recovery workload", step: "recovery deployments", last: "recovery after pod", replacement: "unavailable then read failure", diagnostic: "read refusal recovery evidence failed"},
		{name: "cancel with receipt", step: "refusal 1 status", replacement: "cancel", supervise: "receipt", diagnostic: "context canceled"},
		{name: "failed Docker removal", cleanup: "delete-fail", supervise: "receipt", diagnostic: "delete owned kind cluster"},
		{name: "unproved label absence", cleanup: "delete-read-fail", supervise: "receipt", diagnostic: "verify cleanup of owned kind cluster"},
		{name: "unproved original ID absence", cleanup: "id-residue", supervise: "receipt", diagnostic: "verify absence of owned kind node"},
		{name: "failed original ID read", cleanup: "id-read-fail", diagnostic: "verify absence of owned kind node"},
		{name: "original ID unproved before install", cleanup: "public-config-id-residue", supervise: "receipt", diagnostic: "verify absence of owned kind node"},
		{name: "cancel during final disposal proof", cleanup: "late-cancel", supervise: "receipt", diagnostic: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cleanup := tc.cleanup
			if cleanup == "" {
				cleanup = "witness"
			}
			dir, archive := floorInstallHandoff(t, fixture, cleanup, nil)
			floorInstallStubs(t, fixture, cleanup)
			dep, pod := admissionOperatorFixtures(t, fixture)
			transcript := floorAdmissionTranscript(dep, pod)
			if tc.last == "" {
				tc.last = tc.step
			}
			if tc.step != "" {
				transcript = mutateAdmissionTranscript(t, transcript, tc.step, tc.last, tc.old, tc.replacement)
			}
			if cleanup == "public-config-id-residue" {
				transcript = nil
			}
			server := &admissionTranscriptServer{t: t, calls: transcript, fixture: fixture, child: make(chan *os.Process, 1)}
			endpoint, creds := admissionTestTLS(t, server)
			admissionToolStubs(t, fixture, endpoint, creds)
			scratch := filepath.Join(fixture, "scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-floor"), "floor-admission", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+scratch,
				"DOCKER_HOST=unix:///fixture/docker.sock", "HTTPS_PROXY=http://127.0.0.1:1", "GH_TOKEN="+admissionSecret,
				"KUBECONFIG=/ambient-kubeconfig")
			var ackIn, ackOut *os.File
			if tc.supervise != "" {
				ackIn, ackOut, err = os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = ackIn.Close(); _ = ackOut.Close() }()
				if tc.supervise == "broken" {
					_ = ackIn.Close()
				}
				cmd.ExtraFiles = []*os.File{ackOut}
				cmd.Env = append(cmd.Env, "ASSAYD_FLOOR_DISPOSAL_FD=3")
			}
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			server.child <- cmd.Process
			if ackOut != nil {
				_ = ackOut.Close()
			}
			err = cmd.Wait()
			if tc.diagnostic != "" {
				if err == nil || out.Len() != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
					t.Errorf("expected %q with no stdout, got %v stdout=%q stderr=%q", tc.diagnostic, err, out.String(), stderr.String())
				}
			} else if err != nil || stderr.Len() != 0 || !strings.HasSuffix(out.String(), "PASS a3:floor-admission\n") ||
				strings.Count(out.String(), "PASS a3:") != 1 || !strings.Contains(out.String(), "stable status for 1m0s") ||
				!strings.Contains(out.String(), "same Agent recovered with Available Deployment") ||
				!strings.Contains(out.String(), "original node absent after cleanup") {
				t.Errorf("missing standalone admission verdict: %v stdout=%q stderr=%q", err, out.String(), stderr.String())
			}
			for _, private := range []string{admissionSecret, "private-binding-333", "private-page", "containerd://", "reconcileID", "futureStatus"} {
				if strings.Contains(out.String()+stderr.String(), private) {
					t.Errorf("published private input %q", private)
				}
			}
			server.checkComplete()
			checkAdmissionToolCalls(t, fixture, archive, cleanup)
			unproved := tc.cleanup != "" && tc.cleanup != "late-cancel"
			if tc.supervise == "receipt" {
				got, err := io.ReadAll(ackIn)
				want := "disposed\n"
				if unproved {
					want = ""
				}
				if err != nil || string(got) != want {
					t.Errorf("receipt: got %q, %v, want %q", got, err, want)
				}
			}
			entries, err := os.ReadDir(scratch)
			keep := tc.supervise != "" || unproved
			if err != nil || keep && len(entries) != 1 || !keep && len(entries) != 0 {
				t.Fatalf("scratch custody: keep=%v, entries=%v, err=%v", keep, entries, err)
			}
			if keep {
				marker, err := os.ReadFile(filepath.Join(scratch, entries[0].Name(), "owner-token"))
				if err != nil || !strings.HasPrefix(string(marker), "a3-floor-") {
					t.Errorf("lost actual owner token on retained path: %v", err)
				}
			}
		})
	}
}

func mutateAdmissionTranscript(t *testing.T, seq []floorAdmissionExchange, step, last, old, replacement string) []floorAdmissionExchange {
	t.Helper()
	start, end := -1, -1
	for i, call := range seq {
		if call.step == step {
			start = i
		}
		if call.step == last {
			end = i + 1
		}
	}
	if start < 0 || end <= start {
		t.Fatalf("missing fixture step %q through %q", step, last)
	}
	if old != "" {
		if !strings.Contains(seq[start].response, old) {
			t.Fatalf("fixture step %q missing replacement target %q", step, old)
		}
		seq[start].response = strings.ReplaceAll(seq[start].response, old, replacement)
		return seq[:end]
	}
	switch replacement {
	case "unrelated then read failure":
		seq[start].response = "unrelated"
	case "unavailable then read failure":
		seq[start].response = strings.ReplaceAll(seq[start].response, `"availableReplicas":1`, `"availableReplicas":0`)
	default:
		seq[start].response = replacement
		return seq[:end]
	}
	// An incomplete sample is not permission to pass. Require the next poll
	// to be attempted before failing its first read, rather than waiting wall time.
	return append(seq[:end], floorAdmissionExchange{step: "next poll", method: "GET", path: admissionOpDep, media: "application/json", code: 500, response: `{"message":"` + admissionSecret + `"}`})
}

func admissionOperatorFixtures(t *testing.T, fixture string) (dep, pod string) {
	t.Helper()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	dep = `{"apiVersion":"apps/v1","kind":"Deployment",` + strings.TrimPrefix(read("deployment.json"), "{")
	list := strings.Replace(read("pods.json"), `"state":{"running":{}}`,
		`"restartCount":0,"containerID":"containerd://`+strings.Repeat("c", 64)+`","state":{"running":{"startedAt":"2026-12-14T01:00:00Z"}}`, 1)
	writeFloorFile(t, filepath.Join(fixture, "pods.json"), []byte(list), 0o600)
	var pods struct{ Items []json.RawMessage }
	if err := json.Unmarshal([]byte(list), &pods); err != nil || len(pods.Items) != 1 {
		t.Fatalf("invalid operator fixture: %v", err)
	}
	pod = `{"apiVersion":"v1","kind":"Pod",` + strings.TrimPrefix(string(pods.Items[0]), "{")
	pod = strings.Replace(pod, `"uid":"pod-1"`, `"uid":"pod-1","resourceVersion":"133"`, 1)
	return dep, pod
}

func buildAdmissionClockFixture(t *testing.T, bin string) {
	t.Helper()
	root := repoRoot(t)
	source := filepath.Join(root, "internal", "releaserow", "workload_refusal.go")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	// This overlay is only linked into the fixture executable. All production
	// boundaries, statuses, bounds, and actual mTLS exchanges remain in use.
	const real = `return (refusalClock{now: time.Now, wait: waitRefusalPoll}).witness`
	const fake = `instant := time.Now()
	return (refusalClock{now: func() time.Time { return instant }, wait: func(ctx context.Context, d time.Duration) {
		if ctx.Err() == nil { instant = instant.Add(d) }
	}}).witness`
	if bytes.Count(data, []byte(real)) != 1 {
		t.Fatal("could not find private witness clock build seam")
	}
	path := filepath.Join(bin, "refusal_fixture.go")
	writeFloorFile(t, path, bytes.Replace(data, []byte(real), []byte(fake), 1), 0o600)
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{source: path}})
	if err != nil {
		t.Fatal(err)
	}
	overlayPath := filepath.Join(bin, "overlay.json")
	writeFloorFile(t, overlayPath, overlay, 0o600)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-overlay="+overlayPath, "-o", filepath.Join(bin, "release-floor"), "./hack/release-floor")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build temporal admission fixture: %v\n%s", err, out)
	}
}

type admissionTranscriptServer struct {
	t       *testing.T
	calls   []floorAdmissionExchange
	fixture string
	child   chan *os.Process
	mu      sync.Mutex
	index   int
	since   time.Time
}

func (s *admissionTranscriptServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index >= len(s.calls) {
		s.t.Errorf("unexpected request after last permitted step: %s %s", r.Method, r.URL.RequestURI())
		w.WriteHeader(500)
		return
	}
	want := s.calls[s.index]
	if s.index == 0 {
		data, err := os.ReadFile(filepath.Join(s.fixture, "calls"))
		if err != nil || strings.Count(string(data), "\tget\t-o\tjson\tdeployments.apps\tassayd-agent-operator\t") != 2 {
			s.t.Errorf("API work started without the completed operator identity check: %v", err)
		}
	}
	s.index++
	uri := r.URL.RequestURI()
	if want.media == "text/plain" {
		uri = r.URL.Path
		query := r.URL.Query()
		since, err := time.Parse(time.RFC3339, query.Get("sinceTime"))
		if err != nil || len(query) != 2 || !reflect.DeepEqual(query["container"], []string{"operator"}) || len(query["sinceTime"]) != 1 {
			s.t.Errorf("%s: expected named current operator logs with one fixed time bound", want.step)
		}
		if s.since.IsZero() {
			s.since = since
			if since.After(time.Now()) || time.Since(since) > 10*time.Second {
				s.t.Errorf("%s: log bound did not begin just before fixture create", want.step)
			}
		} else if !since.Equal(s.since) {
			s.t.Errorf("%s: moved the overlapping log lower bound", want.step)
		}
	}
	// Even a log GET negotiates application/json before the PodLog getter
	// returns its text/plain stream, as with kubectl's typed log client.
	if r.Header.Get("Accept") != "application/json" {
		s.t.Errorf("%s: API GET/POST negotiation requires application/json", want.step)
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	if r.Method != want.method || uri != want.path || r.Header.Get("Authorization") != "" ||
		len(r.TLS.PeerCertificates) != 1 || r.TLS.PeerCertificates[0].Subject.CommonName != "admission-kind-admin" {
		s.t.Errorf("%s: unexpected private wire request %s %s", want.step, r.Method, r.URL.RequestURI())
		w.WriteHeader(500)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil || (want.request == "" && (len(body) != 0 || r.Header.Get("Content-Type") != "")) ||
		(want.request != "" && (r.Header.Get("Content-Type") != "application/json" || !sameAdmissionJSON(body, want.request))) {
		s.t.Errorf("%s: unexpected request body %s (read error %v); want %s", want.step, body, err, want.request)
		w.WriteHeader(500)
		return
	}
	if want.response == "cancel" {
		if err := (<-s.child).Signal(syscall.SIGTERM); err != nil {
			s.t.Errorf("interrupt private request: %v", err)
		}
		<-r.Context().Done()
		return
	}
	data := want.response
	switch data {
	case "first", "retry", "unrelated", "truncated":
		data = `{"msg":"` + admissionSecret + `"}` + "\n" + admissionLog(s.since.Add(time.Second), "named-first-reconcile")
		switch want.response {
		case "retry":
			data += admissionLog(s.since.Add(61*time.Second), "named-second-reconcile")
		case "unrelated":
			data += strings.Replace(admissionLog(s.since.Add(61*time.Second), "named-second-reconcile"), `"namespace":"a3-refusal"`, `"namespace":"other"`, 1)
		case "truncated":
			data = strings.TrimSuffix(data, "\n")
		}
	case "oversized":
		data = strings.Repeat(admissionSecret, 10_000)
	}
	w.Header().Set("Content-Type", want.media)
	w.WriteHeader(want.code)
	_, _ = io.WriteString(w, data)
}

func (s *admissionTranscriptServer) checkComplete() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index != len(s.calls) {
		s.t.Errorf("only %d/%d API requests; first missing: %s", s.index, len(s.calls), s.calls[s.index].step)
	}
}

func sameAdmissionJSON(got []byte, want string) bool {
	var actual, expected map[string]any
	if json.Unmarshal(got, &actual) != nil || json.Unmarshal([]byte(want), &expected) != nil {
		return false
	}
	return reflect.DeepEqual(actual, expected)
}

func admissionTestTLS(t *testing.T, handler http.Handler) (addr string, creds [3]string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &x509.Certificate{SerialNumber: big.NewInt(315), Subject: pkix.Name{CommonName: "admission-kind-admin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, client, client, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := func(typ string, data []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data}) }
	clientPEM := pemBytes("CERTIFICATE", der)
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(clientPEM) {
		t.Fatal("invalid client fixture certificate")
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	encode := base64.StdEncoding.EncodeToString
	return server.Listener.Addr().String(), [3]string{encode(pemBytes("CERTIFICATE", server.Certificate().Raw)), encode(clientPEM), encode(pemBytes("EC PRIVATE KEY", keyDER))}
}

func admissionToolStubs(t *testing.T, fixture, endpoint string, creds [3]string) {
	t.Helper()
	const filter = `  'docker container ls --all --quiet --no-trunc --filter id='*)
    [[ "$*" == "container ls --all --quiet --no-trunc --filter id=$owned_id" ]] || exit 65
    case "$scenario" in
      id-read-fail) exit 9 ;;
      id-residue|delete-fail|public-config-id-residue) printf '%s\n' "$owned_id" ;;
      late-cancel) kill -TERM "$PPID" ;;
    esac ;;
`
	for _, name := range []string{"helm", "kind", "kubectl", "docker"} {
		path := filepath.Join(fixture, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		stub := strings.NewReplacer("127.0.0.1:12345", endpoint, "Y2E=", creds[0], "Y2VydA==", creds[1], "a2V5", creds[2]).Replace(string(data))
		stub = strings.Replace(stub, "case \"$tool $*\" in\n", "case \"$tool $*\" in\n"+filter, 1)
		stub = strings.Replace(stub, `    : > "$fixture/owned"
    if [[ "$scenario" == create-success-mixed ]]`, `    if [[ "$scenario" == public-config-id-residue ]]; then /bin/chmod 0644 "$KUBECONFIG"; fi
    : > "$fixture/owned"
    if [[ "$scenario" == create-success-mixed ]]`, 1)
		writeFloorFile(t, path, []byte(stub), 0o700)
	}
}

func checkAdmissionToolCalls(t *testing.T, fixture, archive, scenario string) {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(fixture, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(log)
	if !strings.Contains(calls, "\t--image\tkindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040\t") {
		t.Error("missing exact floor node pin")
	}
	for _, item := range []string{"\tinstall\tassayd\t" + archive + "\t", "\tget\t--raw\t/version\t"} {
		if strings.Contains(calls, item) == (scenario == "public-config-id-residue") {
			t.Errorf("unexpected pinned install call occurrence for %q", item)
		}
	}
	id := strings.Repeat("a", 64)
	remove := strings.Index(calls, "docker\tcontainer\trm\t--force\t--volumes\t"+id+"\t")
	labelAbsence := strings.LastIndex(calls, "docker\tcontainer\tls\t--all\t--quiet\t--no-trunc\t--filter\tlabel=io.x-k8s.kind.cluster=")
	idAbsence := strings.LastIndex(calls, "docker\tcontainer\tls\t--all\t--quiet\t--no-trunc\t--filter\tid="+id+"\t")
	if remove < 0 || idAbsence <= remove || (scenario != "delete-fail" && (labelAbsence <= remove || idAbsence <= labelAbsence)) {
		t.Errorf("owned remove and independent disposal checks missing/out of order (rm=%d label=%d ID=%d)", remove, labelAbsence, idAbsence)
	}
	if strings.Contains(calls, "kind\tdelete\t") || strings.Contains(calls, "\tlogs\t") {
		t.Error("cleanup or log read escaped the private scoped paths")
	}
}
