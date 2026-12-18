// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const (
	vapPath                = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicies"
	vapBinding             = "/apis/admissionregistration.k8s.io/v1/validatingadmissionpolicybindings"
	policyPath             = vapPath + "/a3-workload-refusal"
	bindingPath            = vapBinding + "/a3-workload-refusal-binding"
	dryPath                = "/apis/apps/v1/namespaces/assayd-run-a3-refusal/deployments?dryRun=All"
	boundPath              = "/api/v1/namespaces/assayd-system/configmaps/assayd-run-binding-assayd-run-a3-refusal"
	sourcePath             = "/api/v1/namespaces/a3-refusal"
	runPath                = "/api/v1/namespaces/assayd-run-a3-refusal"
	privateAdmissionOutput = "unreportable-child-output"
)

const testPolicy = `{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicy","metadata":{"name":"a3-workload-refusal"},"spec":{"failurePolicy":"Fail","matchConstraints":{"matchPolicy":"Exact","namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"assayd-run-a3-refusal"}},"objectSelector":{"matchLabels":{"assayd.dev/agent":"refused"}},"resourceRules":[{"operations":["CREATE"],"apiGroups":["apps"],"apiVersions":["v1"],"resources":["deployments"],"scope":"Namespaced"}]},"validations":[{"expression":"false","message":"a3 fixture Deployment refusal","reason":"Forbidden"}]}}`
const testBinding = `{"apiVersion":"admissionregistration.k8s.io/v1","kind":"ValidatingAdmissionPolicyBinding","metadata":{"name":"a3-workload-refusal-binding"},"spec":{"policyName":"a3-workload-refusal","validationActions":["Deny"]}}`
const testDryCause = "ValidatingAdmissionPolicy 'a3-workload-refusal' with binding 'a3-workload-refusal-binding' denied request: a3 fixture Deployment refusal"
const testDryMessage = `deployments.apps "a3-admission-probe" is forbidden: ` + testDryCause

func TestPublishedAdmissionAPISubstage(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		// Require a distinct last observation and assert all attempted deletes.
		last    string
		deletes int
	}{
		{"owned", "", "absent " + policyPath, 2},
		{"propagation", "", "absent " + policyPath, 2},
		{"generation-only-match", "matching dry run", "match " + dryPath, 0},
		{"generation-only-control", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"never-propagates", "deadline", "match " + dryPath, 0},
		{"http-not-forbidden", "matching dry run", "match " + dryPath, 0},
		{"http-ok-forbidden", "matching dry run", "match " + dryPath, 0},
		{"body-code-not-forbidden", "matching dry run", "match " + dryPath, 0},
		{"missing-deployment-details", "matching dry run", "match " + dryPath, 0},
		{"different-deployment", "matching dry run", "match " + dryPath, 0},
		{"different-deployment-group", "matching dry run", "match " + dryPath, 0},
		{"different-deployment-kind", "matching dry run", "match " + dryPath, 0},
		{"no-policy-cause", "matching dry run", "match " + dryPath, 0},
		{"wrong-policy-cause", "matching dry run", "match " + dryPath, 0},
		{"extra-policy-cause", "matching dry run", "match " + dryPath, 0},
		{"not-failure", "matching dry run", "match " + dryPath, 0},
		{"status-gvk", "matching dry run", "match " + dryPath, 0},
		{"unknown-status-field", "matching dry run", "match " + dryPath, 0},
		{"plain-refusal", "matching dry run", "match " + dryPath, 0},
		{"plain-refusal-json-type", "matching dry run", "match " + dryPath, 0},
		{"json-with-plain-type", "matching dry run", "match " + dryPath, 0},
		{"multiple-content-types", "matching dry run", "match " + dryPath, 0},
		{"invalid-reason", "matching dry run", "match " + dryPath, 0},
		{"missing-policy", "matching dry run", "match " + dryPath, 0},
		{"other-binding", "matching dry run", "match " + dryPath, 0},
		{"other-message", "matching dry run", "match " + dryPath, 0},
		{"rbac", "matching dry run", "match " + dryPath, 0},
		{"transport", "matching dry run", "match " + dryPath, 0},
		{"transport-with-denial", "matching dry run", "match " + dryPath, 0},
		{"missing-content-type", "matching dry run", "match " + dryPath, 0},
		{"trailing-status", "matching dry run", "match " + dryPath, 0},
		{"malformed-match", "matching dry run", "match " + dryPath, 0},
		{"control-wrong-http", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-missing-time", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-missing-uid", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-invalid-uid", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-invalid-time", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-persisted", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-read-error", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-extra-field", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"control-extra-value", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"nonmatch-denied", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"nonmatch-malformed", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"nonmatch-spoofed", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"nonmatch-wrong-spec", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"nonmatch-empty", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"oversized-control", "nonmatching dry run", "nonmatch " + dryPath, 0},
		{"source-uid", "source Namespace", "get " + sourcePath, 0},
		{"run-name", "run Namespace", "get " + runPath, 0},
		{"run-uid", "run Namespace", "get " + runPath, 0},
		{"run-nonce", "run Namespace binding", "get " + boundPath, 0},
		{"binding-owner", "run Namespace binding", "get " + boundPath, 0},
		{"binding-ns-spoof", "run Namespace binding", "get " + boundPath, 0},
		{"binding-replaced", "run Namespace binding", "get " + boundPath, 0},
		{"bound-nonce-changed", "run Namespace binding", "get " + boundPath, 0},
		{"create-spoofed-policy", "policy receipt", "create " + vapPath, 0},
		{"create-unscoped-policy", "policy receipt", "create " + vapPath, 0},
		{"create-invalid-policy", "policy receipt", "create " + vapPath, 0},
		{"create-unknown-spec", "policy receipt", "create " + vapPath, 0},
		{"preexisting-policy", "policy receipt", "create " + vapPath, 0},
		{"create-spoofed-binding", "binding receipt", "create " + vapBinding, 0},
		{"policy-replaced-before-lift", "policy identity", "get " + policyPath, 0},
		{"policy-replaced", "policy identity", "get " + policyPath, 0},
		{"policy-changed", "policy identity", "get " + policyPath, 0},
		{"binding-changed", "binding identity", "get " + bindingPath, 0},
		{"cancel-before", "canceled", "", 0},
		{"cancel-probe", "canceled", "match " + dryPath, 0},
		{"cancel-lift", "canceled", "get " + bindingPath, 0},
		{"cancel-after-delete", "canceled", "delete " + bindingPath, 1},
		{"late-control", "deadline", "nonmatch " + dryPath, 0},
		{"late-body", "deadline", "nonmatch " + dryPath, 0},
		{"delete-foreign-receipt", "delete refusal binding", "delete " + bindingPath, 1},
		{"delete-conflict", "delete refusal binding", "delete " + bindingPath, 1},
		{"binding-remains", "prove refusal binding absent", "absent " + bindingPath, 2},
		{"binding-notfound-http-200", "prove refusal binding absent", "absent " + bindingPath, 2},
		{"policy-notfound-http-403", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-body-code", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-wrong-group", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-wrong-kind", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-no-details", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-wrong-message", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-notfound-plain", "prove refusal policy absent", "absent " + policyPath, 2},
		{"policy-other-not-found", "prove refusal policy absent", "absent " + policyPath, 2},
		{"complete-witness", "", "absent " + policyPath, 2},
		{"no-retry-no-lift", "stable refusal", "get " + policyPath, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			// Advance the convergence clock deterministically; a request still
			// carries its own deadline and context.
			var elapsed time.Duration
			clock := refusalClock{now: func() time.Time { return start.Add(elapsed) }, wait: func(_ context.Context, d time.Duration) { elapsed += d }}
			var calls []string
			var matched, deleted int
			phase := "setup"
			send := func(req *http.Request) (*http.Response, error) {
				if _, ok := req.Context().Deadline(); !ok {
					t.Fatal("unbounded API request")
				}
				wantHeaders := http.Header{"Accept": {"application/json"}}
				var payload []byte
				if req.Body != nil {
					defer func() { _ = req.Body.Close() }()
					var err error
					payload, err = io.ReadAll(req.Body)
					if err != nil {
						t.Fatal(err)
					}
					wantHeaders.Set("Content-Type", "application/json")
				}
				if req.URL.IsAbs() || req.Host != "" || req.URL.User != nil || !reflect.DeepEqual(req.Header, wantHeaders) {
					t.Fatal("request selected a target, credentials, or non-JSON negotiation")
				}
				verb, path := strings.ToLower(req.Method), req.URL.RequestURI()
				if verb == "post" {
					verb = "create"
				}
				if path == dryPath && verb == "create" {
					label := admissionTestObject(t, payload).field(t, "metadata").field(t, "labels")["assayd.dev/agent"]
					switch label {
					case "refused":
						verb = "match"
						matched++
					case "healthy":
						verb = "nonmatch"
					default:
						t.Fatalf("unexpected probe label: %v", label)
					}
				}
				if verb == "get" && deleted != 0 {
					verb = "absent"
				}
				if verb == "delete" {
					deleted++
				}
				calls = append(calls, verb+" "+path)
				if tc.name == "cancel-probe" && verb == "match" || tc.name == "cancel-lift" && phase == "lift" && path == bindingPath && verb == "get" || tc.name == "cancel-after-delete" && verb == "delete" {
					cancel()
				}
				if tc.name == "late-control" && verb == "nonmatch" {
					// Cancellation has not fired, but the reply crossed the effective I/O cutoff.
					elapsed += 5 * time.Second
				}
				resp, err := admissionTestResponse(t, tc.name, phase, verb, matched, path, payload)
				if tc.name == "late-body" && verb == "nonmatch" {
					resp.Body = &admissionTestLateBody{ReadCloser: resp.Body, advance: func() { elapsed += 5 * time.Second }}
				}
				return resp, err
			}
			if tc.name == "cancel-before" {
				cancel()
			}
			lift, err := clock.prepareWorkloadRefusalAdmission(ctx, "source-uid", "run-uid", send)
			if err != nil && lift != nil {
				t.Fatal("failed setup returned a lift")
			}
			if err == nil && lift == nil {
				t.Fatal("successful setup did not return a lift")
			}
			if tc.name == "policy-replaced-before-lift" && err == nil {
				t.Fatal("setup handed off after policy replacement")
			}
			if err == nil {
				remove := func(ctx context.Context) error {
					phase = "lift"
					return lift(ctx)
				}
				if tc.name == "complete-witness" || tc.name == "no-retry-no-lift" {
					readRefused := func(context.Context) (WorkloadRefusalSample, error) {
						log := refusalLog
						if elapsed >= time.Minute && tc.name == "complete-witness" {
							log += refusalRetryLog
						}
						return WorkloadRefusalSample{refusalAgent("100", refusalStatus), emptyRefusalDeployments(), []byte(log)}, nil
					}
					readRecovery := func(context.Context) (WorkloadRefusalSample, error) {
						if deleted != 2 || calls[len(calls)-1] != "absent "+policyPath {
							t.Fatal("recovery before proved lift")
						}
						return WorkloadRefusalSample{Agent: refusalAgent("102", recoveryStatus), Deployments: []byte(recoveryDeployment)}, nil
					}
					var evidence WorkloadRefusalEvidence
					evidence, err = clock.witness(ctx, "agent-uid", 1, readRefused, remove, readRecovery)
					if err == nil && evidence.StableFor != time.Minute {
						t.Fatalf("unexpected stable duration %s", evidence.StableFor)
					}
				} else {
					err = remove(ctx)
				}
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), privateAdmissionOutput) {
				t.Fatalf("want private failure naming %q, got %v", tc.want, err)
			}
			if deleted != tc.deletes || (tc.last == "" && len(calls) != 0) || (tc.last != "" && (len(calls) == 0 || calls[len(calls)-1] != tc.last)) {
				t.Fatalf("unexpected command sequence: %v", calls)
			}
			if tc.deletes == 2 {
				want := []string{"delete " + bindingPath, "delete " + policyPath, "absent " + bindingPath, "absent " + policyPath}
				tail := calls[len(calls)-4:]
				if tc.last == "absent "+bindingPath {
					want, tail = want[:3], calls[len(calls)-3:]
				}
				if !slices.Equal(tail, want) {
					t.Fatalf("delete/absence order: got %v, want %v", tail, want)
				}
			}
			if tc.name == "propagation" && (matched != 2 || elapsed != 2*time.Second) {
				t.Fatalf("expected one bounded retry after valid admission: %d, %s", matched, elapsed)
			}
			if tc.name == "never-propagates" && (matched != 15 || elapsed != 30*time.Second) {
				t.Fatalf("unexpected propagation deadline/poll: %d, %s", matched, elapsed)
			}
			if tc.last == "match "+dryPath && tc.name != "never-propagates" && matched != 1 {
				t.Fatalf("retried an invalid or unsuccessful probe %d times", matched)
			}
		})
	}
}

type admissionTestJSON map[string]any

func admissionTestObject(t *testing.T, payload []byte) admissionTestJSON {
	t.Helper()
	var obj admissionTestJSON
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		t.Fatalf("invalid test JSON: %v", err)
	}
	return obj
}

func (obj admissionTestJSON) field(t *testing.T, name string) admissionTestJSON {
	t.Helper()
	child, ok := obj[name].(map[string]any)
	if !ok {
		t.Fatalf("invalid JSON field %s", name)
	}
	return child
}

func admissionTestResponse(t *testing.T, scenario, phase, verb string, count int, path string, payload []byte) (*http.Response, error) {
	t.Helper()
	var obj admissionTestJSON
	switch path {
	case sourcePath, runPath:
		name, uid := "a3-refusal", "source-uid"
		if path == runPath {
			name, uid = "assayd-run-a3-refusal", "run-uid"
		}
		if path == sourcePath && scenario == "source-uid" || path == runPath && scenario == "run-uid" {
			uid = "foreign"
		}
		obj = admissionTestObject(t, fmt.Appendf(nil, `{"kind":"Namespace","apiVersion":"v1","metadata":{"name":%q,"uid":%q,"resourceVersion":"2","labels":{"kubernetes.io/metadata.name":%q}},"status":{"phase":"Active"}}`, name, uid, name))
		if path == runPath {
			meta := obj.field(t, "metadata")
			if scenario == "run-name" {
				meta.field(t, "labels")["kubernetes.io/metadata.name"] = "other"
			}
			meta["annotations"] = map[string]string{"assayd.dev/binding-nonce": "run-nonce"}
			if scenario == "run-nonce" || scenario == "bound-nonce-changed" && count != 0 {
				meta["annotations"] = map[string]string{"assayd.dev/binding-nonce": "foreign-nonce"}
			}
		}
	case boundPath:
		obj = admissionTestObject(t, []byte(`{"kind":"ConfigMap","apiVersion":"v1","metadata":{"namespace":"assayd-system","name":"assayd-run-binding-assayd-run-a3-refusal","uid":"binding-config-uid","resourceVersion":"4"},"data":{"schemaVersion":"1","state":"Bound","sourceNamespace":"a3-refusal","sourceNamespaceUID":"source-uid","runNamespace":"assayd-run-a3-refusal","runNamespaceUID":"run-uid","nonce":"run-nonce"}}`))
		if scenario == "binding-owner" {
			obj.field(t, "data")["sourceNamespaceUID"] = "foreign"
		}
		if scenario == "binding-ns-spoof" {
			obj.field(t, "metadata")["namespace"] = "foreign"
		}
		if scenario == "binding-replaced" && count != 0 {
			obj.field(t, "metadata")["uid"] = "foreign"
		}
		if scenario == "bound-nonce-changed" && count != 0 {
			obj.field(t, "data")["nonce"] = "foreign-nonce"
		}
	case vapPath, vapBinding, policyPath, bindingPath:
		return admissionTestPolicyResponse(t, scenario, phase, verb, path, payload), nil
	case dryPath:
		return admissionTestDryResponse(t, scenario, verb, count, payload)
	default:
		t.Fatalf("unexpected path: %q", path)
	}
	return testJSONResponse(t, http.StatusOK, obj), nil
}

func testJSONResponse(t *testing.T, code int, obj admissionTestJSON) *http.Response {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(data))}
}

func admissionTestPolicyResponse(t *testing.T, scenario, phase, verb, path string, payload []byte) *http.Response {
	t.Helper()
	policy := path == vapPath || path == policyPath
	manifest, resource, rv, uid := testPolicy, "validatingadmissionpolicies", "11", "policy-uid"
	if !policy {
		manifest, resource, rv, uid = testBinding, "validatingadmissionpolicybindings", "21", "vap-binding-uid"
	}
	obj := admissionTestObject(t, []byte(manifest))
	if verb == "create" || verb == "delete" {
		want := obj
		if verb == "delete" {
			want = admissionTestObject(t, fmt.Appendf(nil, `{"kind":"DeleteOptions","apiVersion":"v1","preconditions":{"uid":%q,"resourceVersion":%q}}`, uid, rv))
		}
		if !reflect.DeepEqual(admissionTestObject(t, payload), want) {
			t.Fatalf("unexpected %s body: %s", verb, payload)
		}
	}
	meta := obj.field(t, "metadata")
	name := meta["name"]
	meta["uid"], meta["resourceVersion"], meta["generation"] = uid, rv, 1
	if policy {
		obj["status"] = map[string]any{"typeChecking": map[string]any{}}
	}
	switch verb {
	case "create":
		meta["resourceVersion"] = "10"
		switch {
		case policy && scenario == "create-spoofed-policy" || !policy && scenario == "create-spoofed-binding":
			meta["name"] = "foreign"
		case policy && scenario == "create-unscoped-policy":
			delete(obj.field(t, "spec").field(t, "matchConstraints"), "objectSelector")
		case policy && scenario == "create-invalid-policy":
			obj.field(t, "spec")["failurePolicy"] = "Ignore"
		case policy && scenario == "create-unknown-spec":
			obj.field(t, "spec")["unknown"] = privateAdmissionOutput
		case policy && scenario == "preexisting-policy":
			return testJSONResponse(t, http.StatusConflict, obj)
		}
		return testJSONResponse(t, http.StatusCreated, obj)
	case "get":
		switch {
		case policy && (scenario == "policy-replaced" && phase == "lift" || scenario == "policy-replaced-before-lift"):
			meta["uid"] = "foreign"
		case policy && scenario == "policy-changed" && phase == "lift":
			meta["generation"] = 2
		case !policy && scenario == "binding-changed" && phase == "lift":
			obj.field(t, "spec")["validationActions"] = []string{"Warn"}
		}
	case "delete":
		if !policy && scenario == "delete-conflict" {
			return testJSONResponse(t, http.StatusConflict, admissionTestJSON{"message": privateAdmissionOutput})
		}
		if !policy && scenario == "delete-foreign-receipt" {
			uid = "foreign-binding-uid"
		}
		obj = admissionTestObject(t, fmt.Appendf(nil, `{"kind":"Status","apiVersion":"v1","status":"Success","details":{"name":%q,"group":"admissionregistration.k8s.io","kind":%q,"uid":%q}}`, name, resource, uid))
	case "absent":
		if !policy && scenario == "binding-remains" {
			return testJSONResponse(t, http.StatusOK, obj)
		}
		if policy && scenario == "policy-other-not-found" {
			name = "other"
		}
		message := fmt.Sprintf("%s.admissionregistration.k8s.io %q not found", resource, name)
		obj = admissionTestObject(t, fmt.Appendf(nil, `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","code":404,"reason":"NotFound","message":%q,"details":{"name":%q,"group":"admissionregistration.k8s.io","kind":%q}}`, message, name, resource))
		code := http.StatusNotFound
		switch {
		case !policy && scenario == "binding-notfound-http-200":
			code = http.StatusOK
		case policy && scenario == "policy-notfound-http-403":
			code = http.StatusForbidden
		case policy && scenario == "policy-notfound-body-code":
			obj["code"] = 403
		case policy && scenario == "policy-notfound-wrong-group":
			obj.field(t, "details")["group"] = "foreign"
		case policy && scenario == "policy-notfound-wrong-kind":
			obj.field(t, "details")["kind"] = "deployments"
		case policy && scenario == "policy-notfound-no-details":
			delete(obj, "details")
		case policy && scenario == "policy-notfound-wrong-message":
			obj["message"] = privateAdmissionOutput
		case policy && scenario == "policy-notfound-plain":
			resp := testJSONResponse(t, code, nil)
			resp.Body = io.NopCloser(strings.NewReader("Error from server (NotFound): " + message + "\n"))
			return resp
		}
		return testJSONResponse(t, code, obj)
	default:
		t.Fatalf("unexpected policy verb %q", verb)
	}
	return testJSONResponse(t, http.StatusOK, obj)
}

func admissionTestDryResponse(t *testing.T, scenario, verb string, count int, payload []byte) (*http.Response, error) {
	t.Helper()
	if verb != "match" && verb != "nonmatch" {
		t.Fatalf("unexpected dry-run verb %q", verb)
	}
	obj := admissionTestObject(t, payload)
	label := "refused"
	if verb == "nonmatch" {
		label = "healthy"
	}
	want := fmt.Appendf(nil, `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"a3-admission-probe","namespace":"assayd-run-a3-refusal","labels":{"assayd.dev/agent":%q}},"spec":{"replicas":0,"selector":{"matchLabels":{"app":"a3-admission-probe"}},"template":{"metadata":{"labels":{"app":"a3-admission-probe"}},"spec":{"containers":[{"name":"probe","image":"ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21"}]}}}}`, label)
	if !reflect.DeepEqual(obj, admissionTestObject(t, want)) {
		t.Fatal("wrong probe manifest")
	}
	meta := obj.field(t, "metadata")
	meta["generation"] = 1
	if scenario != "generation-only-match" && scenario != "generation-only-control" {
		meta["uid"], meta["creationTimestamp"] = "595f71b0-5656-4ec7-9f0f-577f9ba480d3", "2026-12-14T01:02:03Z"
	}
	if verb == "match" {
		switch {
		case scenario == "never-propagates", scenario == "propagation" && count == 1, scenario == "generation-only-match":
			return testJSONResponse(t, http.StatusCreated, obj), nil
		case scenario == "transport":
			return nil, errors.New(privateAdmissionOutput)
		case scenario == "transport-with-denial":
			return testDryFailure(t, scenario), errors.New(privateAdmissionOutput)
		default:
			return testDryFailure(t, scenario), nil
		}
	}
	code := http.StatusCreated
	switch scenario {
	case "nonmatch-denied":
		return testDryFailure(t, scenario), nil
	case "nonmatch-malformed":
		resp := testJSONResponse(t, code, nil)
		resp.Body = io.NopCloser(strings.NewReader(`{"kind":"Deployment","kind":"Deployment"}`))
		return resp, nil
	case "nonmatch-empty":
		resp := testJSONResponse(t, code, nil)
		resp.Body = http.NoBody
		return resp, nil
	case "nonmatch-spoofed":
		meta.field(t, "labels")["assayd.dev/agent"] = "refused"
	case "nonmatch-wrong-spec":
		obj.field(t, "spec")["replicas"] = 1
	case "control-wrong-http":
		code = http.StatusForbidden
	case "control-missing-time":
		delete(meta, "creationTimestamp")
	case "control-missing-uid":
		delete(meta, "uid")
	case "control-invalid-uid":
		meta["uid"] = "invalid"
	case "control-invalid-time":
		meta["creationTimestamp"] = privateAdmissionOutput
	case "control-persisted":
		meta["resourceVersion"] = "101"
	case "control-read-error":
		resp := testJSONResponse(t, code, obj)
		resp.Body = io.NopCloser(io.MultiReader(resp.Body, admissionTestReadError{}))
		return resp, nil
	case "control-extra-field":
		obj["reason"] = privateAdmissionOutput
	case "control-extra-value":
		resp := testJSONResponse(t, code, obj)
		resp.Body = io.NopCloser(io.MultiReader(resp.Body, strings.NewReader(`{"kind":"Status","status":"Success"}`)))
		return resp, nil
	case "oversized-control":
		resp := testJSONResponse(t, code, obj)
		resp.Body = io.NopCloser(io.MultiReader(resp.Body, strings.NewReader(strings.Repeat(" ", (256<<10)+16))))
		return resp, nil
	}
	return testJSONResponse(t, code, obj), nil
}

type admissionTestReadError struct{}

func (admissionTestReadError) Read([]byte) (int, error) { return 0, errors.New(privateAdmissionOutput) }

type admissionTestLateBody struct {
	io.ReadCloser
	advance func()
}

func (r *admissionTestLateBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err == io.EOF {
		r.advance()
	}
	return n, err
}

func testDryFailure(t *testing.T, scenario string) *http.Response {
	t.Helper()
	obj := admissionTestObject(t, fmt.Appendf(nil, `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","code":403,"reason":"Forbidden","message":%q,"details":{"group":"apps","kind":"deployments","name":"a3-admission-probe","causes":[{"message":%q}]}}`, testDryMessage, testDryCause))
	details := obj.field(t, "details")
	code := http.StatusForbidden
	switch scenario {
	case "http-not-forbidden":
		code = http.StatusBadRequest
	case "http-ok-forbidden":
		code = http.StatusOK
	case "body-code-not-forbidden":
		obj["code"] = 400
	case "invalid-reason":
		obj["reason"] = "Invalid"
	case "missing-deployment-details":
		delete(obj, "details")
	case "different-deployment":
		details["name"] = "other"
	case "different-deployment-group":
		details["group"] = "other"
	case "different-deployment-kind":
		details["kind"] = "Deployment"
	case "no-policy-cause":
		delete(details, "causes")
	case "wrong-policy-cause":
		details["causes"] = []admissionTestJSON{{"message": privateAdmissionOutput}}
	case "extra-policy-cause":
		details["causes"] = []admissionTestJSON{{"message": testDryCause}, {"message": privateAdmissionOutput}}
	case "not-failure":
		obj["status"] = "Success"
	case "status-gvk":
		obj["apiVersion"] = "apps/v1"
	case "unknown-status-field":
		obj["unrecognized"] = privateAdmissionOutput
	case "missing-policy":
		obj["message"] = `deployments.apps "a3-admission-probe" is forbidden: a3 fixture Deployment refusal`
	case "other-binding":
		obj["message"] = strings.Replace(testDryMessage, "a3-workload-refusal-binding", "other", 1)
	case "other-message":
		obj["message"] = strings.Replace(testDryMessage, "a3 fixture Deployment refusal", privateAdmissionOutput, 1)
	case "rbac":
		obj["message"] = `deployments.apps is forbidden: User "probe" cannot create resource "deployments"`
		delete(details, "causes")
	}
	resp := testJSONResponse(t, code, obj)
	switch scenario {
	case "json-with-plain-type", "plain-refusal":
		resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
	case "multiple-content-types":
		resp.Header.Add("Content-Type", "text/plain")
	case "missing-content-type":
		resp.Header.Del("Content-Type")
	}
	switch scenario {
	case "malformed-match":
		resp.Body = io.NopCloser(strings.NewReader(`{"kind":`))
	case "plain-refusal", "plain-refusal-json-type":
		resp.Body = io.NopCloser(strings.NewReader("Error from server (Forbidden): " + testDryMessage + "\n"))
	case "trailing-status":
		resp.Body = io.NopCloser(io.MultiReader(resp.Body, strings.NewReader(`{"kind":"Deployment"}`)))
	}
	return resp
}

func TestAdmissionAPIRejectsMissingNamespaceAuthority(t *testing.T) {
	for _, tc := range [][2]types.UID{{"", "run-uid"}, {"source-uid", ""}, {"uid", "uid"}} {
		lift, err := PrepareWorkloadRefusalAdmission(t.Context(), tc[0], tc[1], func(*http.Request) (*http.Response, error) {
			t.Fatal("missing Namespace UID reached transport")
			return nil, nil
		})
		if err == nil || lift != nil {
			t.Fatal("accepted missing or ambiguous Namespace UID")
		}
	}
}

func TestAdmissionHTTPProofOverTLS(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		wireCode           int
		body               string
		truncated, want    bool
	}{
		{"forbidden", "POST", dryPath, 403, "", false, true},
		{"forbidden-body-on-400", "POST", dryPath, 400, "", false, false},
		{"truncated-forbidden", "POST", dryPath, 403, "", true, false},
		{"notfound", "GET", policyPath, 404, `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","message":"validatingadmissionpolicies.admissionregistration.k8s.io \"a3-workload-refusal\" not found","reason":"NotFound","details":{"name":"a3-workload-refusal","group":"admissionregistration.k8s.io","kind":"validatingadmissionpolicies"},"code":404}`, false, true},
		{"notfound-body-on-200", "GET", policyPath, 200, `{"kind":"Status","apiVersion":"v1","metadata":{},"status":"Failure","message":"validatingadmissionpolicies.admissionregistration.k8s.io \"a3-workload-refusal\" not found","reason":"NotFound","details":{"name":"a3-workload-refusal","group":"admissionregistration.k8s.io","kind":"validatingadmissionpolicies"},"code":404}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				fixture := testDryFailure(t, "")
				data, err := io.ReadAll(fixture.Body)
				_ = fixture.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				body = string(data)
			}
			server, ca, cert, key := kindTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.RequestURI() != tc.path || r.Header.Get("Accept") != "application/json" ||
					(r.Method == "POST" && r.Header.Get("Content-Type") != "application/json") {
					t.Error("wrong request method, path, query or JSON content type")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.truncated {
					// A complete JSON value in an incomplete HTTP response is not proof.
					w.Header().Set("Content-Length", fmt.Sprint(len(body)+1))
				}
				w.WriteHeader(tc.wireCode)
				_, _ = io.WriteString(w, body)
			}))
			addr := netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "https://"))
			config := writeKindTestConfig(t, kindTestConfig(addr.String(), ca, cert, key), 0o600)
			target, err := ReadKindAPITarget(config, kindTestContext, addr)
			if err != nil {
				t.Fatal(err)
			}
			api, err := target.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer api.Close()
			a := refusalAdmission{clock: refusalClock{now: time.Now}, request: api.Request}
			var proved bool
			if tc.method == "POST" {
				admitted, denied, err := a.dryRun(t.Context(), "refused")
				proved = err == nil && !admitted && denied
			} else {
				policy, _ := refusalAdmissionObjects()
				proved = a.absent(t.Context(), policy) == nil
			}
			if proved != tc.want {
				t.Fatalf("proved=%t, want %t", proved, tc.want)
			}
		})
	}
}

func TestAdmissionHTTPBodyCustody(t *testing.T) {
	for _, tc := range []struct {
		name, contentType string
		wantRead          int
	}{
		{"oversized", "application/json", (256 << 10) + 1},
		{"wrong-media", "text/plain", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &admissionTestBody{Reader: strings.NewReader(strings.Repeat(" ", 1<<20))}
			a := refusalAdmission{clock: refusalClock{now: time.Now}, request: func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {tc.contentType}}, Body: body}, nil
			}}
			if _, _, err := a.dryRun(t.Context(), "refused"); err == nil || !body.closed || body.read != tc.wantRead {
				t.Fatalf("invalid response: err=%v, body closed=%t, bytes read=%d (want %d)", err, body.closed, body.read, tc.wantRead)
			}
		})
	}
}

type admissionTestBody struct {
	io.Reader
	read   int
	closed bool
}

func (b *admissionTestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read += n
	return n, err
}

func (b *admissionTestBody) Close() error {
	b.closed = true
	return nil
}
