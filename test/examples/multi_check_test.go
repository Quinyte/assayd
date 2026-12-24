// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	schemavalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalclient"
	"github.com/Quinyte/assayd/internal/testkit"
)

const multiCheckSuite = "multi-check-suite.yaml"

// crdRefusals validates the example file against the GENERATED EvalSuite CRD
// (config/crd), with the API server's own schema validator and its CEL
// validator, and returns every refusal. No rule is copied into this file, so a
// rule the CRD gains is applied to the example without a change here.
//
// It is the validation an API server runs on `kubectl apply`, without the
// server: admission policies and RBAC are not exercised.
func crdRefusals(t *testing.T, data []byte) []string {
	t.Helper()
	var obj map[string]any
	if err := yaml.Unmarshal(data, &obj); err != nil {
		t.Fatalf("parse %s: %v", multiCheckSuite, err)
	}
	crd := testkit.GeneratedCRD(t, "assayd.dev_evalsuites.yaml")
	if got, want := obj["kind"], crd.Spec.Names.Kind; got != want {
		return []string{fmt.Sprintf("kind is %v, want %s", got, want)}
	}
	version := crd.Spec.Versions[0]
	if got, want := obj["apiVersion"], crd.Spec.Group+"/"+version.Name; got != want {
		return []string{fmt.Sprintf("apiVersion is %v, want %s", got, want)}
	}
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		version.Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatalf("convert schema: %v", err)
	}

	var out []string
	schemaValidator, _, err := schemavalidation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	for _, e := range schemavalidation.ValidateCustomResource(field.NewPath(""), obj, schemaValidator) {
		out = append(out, e.Error())
	}
	structural, err := structuralschema.NewStructural(&internal)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	if celValidator == nil {
		t.Fatal("the generated EvalSuite CRD carries no CEL rule at all")
	}
	celErrs, _ := celValidator.Validate(context.Background(), field.NewPath(""), structural, obj, nil, celconfig.RuntimeCELCostBudget)
	for _, e := range celErrs {
		if e.Type == field.ErrorTypeInternal {
			t.Fatalf("CEL evaluation failed, which is not a refusal: %v", e)
		}
		out = append(out, e.Error())
	}
	return out
}

// startResponder runs the real responder with env and returns its address as
// IP:port, the form the eval client requires. It is stopped when t ends.
func startResponder(t *testing.T, binPath string, env []string) string {
	t.Helper()
	port := getFreePort(t)
	cmd := exec.Command(binPath)
	// Only what the manifest sets: an ANSWER_PREFIX in the developer's shell
	// must not change which revision this is.
	cmd.Env = append(append([]string{}, env...), fmt.Sprintf("PORT=%d", port))
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start responder: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	waitForReady(t, "http://"+addr+"/healthz", 5*time.Second)
	return addr
}

// runSuite sends every case of the suite to addr with the operator's own eval
// client, so the answer is read and scored by the operator's code and not by a
// copy in this file. Two things differ from a real run: the path is the
// responder's HTTP+JSON path written out here, where the operator takes it
// from the Agent Card, and the case timeout is the client's default.
func runSuite(t *testing.T, addr string, suite *assaydv1alpha1.EvalSuite) map[string]evalclient.Outcome {
	t.Helper()
	client := evalclient.New()
	outcomes := make(map[string]evalclient.Outcome, len(suite.Spec.Dataset.Cases))
	for _, c := range suite.Spec.Dataset.Cases {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		outcome, err := client.Send(ctx, evalclient.Case{
			Address: addr,
			Path:    "/message:send",
			Message: c.Message,
			Expect:  c.Expect,
		})
		cancel()
		if err != nil {
			t.Fatalf("case %s could not be sent: %v", c.ID, err)
		}
		outcomes[c.ID] = outcome
	}
	return outcomes
}

// The file is one the generated EvalSuite CRD admits, and it is the example
// its comments describe: four cases, both kinds of check, no metric (so every
// case must pass), and a name that does not collide with echo-suite.yaml.
func TestMultiCheckSuiteShape(t *testing.T) {
	if refusals := crdRefusals(t, readFile(t, multiCheckSuite)); len(refusals) > 0 {
		t.Fatalf("the generated EvalSuite CRD refuses %s:\n  %s", multiCheckSuite, strings.Join(refusals, "\n  "))
	}

	suite := decodeSuite(t, multiCheckSuite)
	cases := suite.Spec.Dataset.Cases
	if errs := validation.IsDNS1123Subdomain(suite.Name); len(errs) > 0 {
		t.Errorf("metadata.name %q is not a name the API server accepts: %v", suite.Name, errs)
	}
	if suite.Name == decodeSuite(t, "echo-suite.yaml").Name {
		t.Errorf("the suite is named %q, the same as echo-suite.yaml; applying one would replace the other", suite.Name)
	}
	// The file's comments and the README both say four.
	if len(cases) != 4 {
		t.Errorf("the suite has %d cases; its comments and examples/README.md say four", len(cases))
	}
	// Its comments say every case must pass, which holds only with no metric.
	if len(suite.Spec.Metrics) != 0 {
		t.Errorf("the suite sets spec.metrics, so a revision could pass with a failed case; its comments say every case must pass")
	}
	var contains, equals int
	for _, c := range cases {
		if c.Expect.Contains != "" {
			contains++
		}
		if c.Expect.Equals != "" {
			equals++
		}
	}
	if contains == 0 || equals == 0 {
		t.Errorf("the suite has %d contains and %d equals checks; the example must show both", contains, equals)
	}
}

// The echo agent passes every check, and the bad revision fails at least one,
// measured by running the real responder with each manifest's env and sending
// the suite with the operator's eval client.
func TestMultiCheckSuiteAgainstTheResponder(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "responder")
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Dir = filepath.Join(repoRoot(t), "test", "responder")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build responder: %v\n%s", err, out)
	}
	suite := decodeSuite(t, multiCheckSuite)

	t.Run("the echo agent passes every check", func(t *testing.T) {
		addr := startResponder(t, binPath, extractEnv(decodeAgent(t, "echo-agent.yaml")))
		for id, outcome := range runSuite(t, addr, suite) {
			if !outcome.Passed {
				t.Errorf("case %s failed with reason %s; the gate would hold the echo agent", id, outcome.Reason)
			}
		}
	})

	// The issue asks for at least one failure. The file's comments say all
	// four fail, so that is what is pinned.
	t.Run("the bad revision fails every check", func(t *testing.T) {
		addr := startResponder(t, binPath, extractEnv(decodeAgent(t, "bad-revision.yaml")))
		for id, outcome := range runSuite(t, addr, suite) {
			// A wrong answer, and not a responder that could not be reached:
			// that would fail every suite and prove nothing about this one.
			if outcome.Passed || outcome.Reason != evalclient.ReasonMismatch {
				t.Errorf("case %s: passed=%v reason=%q, want a failure with reason %s",
					id, outcome.Passed, outcome.Reason, evalclient.ReasonMismatch)
			}
		}
	})
}

// The README's file table has a row for the suite. A mention in prose is not
// a row.
func TestMultiCheckSuiteIsInTheReadme(t *testing.T) {
	for _, line := range strings.Split(string(readFile(t, "README.md")), "\n") {
		if strings.HasPrefix(line, "| `"+multiCheckSuite+"` |") {
			return
		}
	}
	t.Errorf("examples/README.md has no file-table row for %s", multiCheckSuite)
}
