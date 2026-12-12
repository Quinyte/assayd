// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const conformanceWorkflowPath = "../../.github/workflows/conformance-cluster.yml"

// conformanceWorkflow is the part of conformance-cluster.yml these tests
// read: its triggers, its env, and the jobs' steps.
type conformanceWorkflow struct {
	On struct {
		Schedule         []map[string]string `yaml:"schedule"`
		WorkflowDispatch *yaml.Node          `yaml:"workflow_dispatch"`
		PullRequest      struct {
			Paths []string `yaml:"paths"`
		} `yaml:"pull_request"`
	} `yaml:"on"`
	Env  map[string]string `yaml:"env"`
	Jobs map[string]job    `yaml:"jobs"`
}

func loadConformance(t *testing.T) (conformanceWorkflow, map[string]any) {
	t.Helper()
	b, err := os.ReadFile(conformanceWorkflowPath)
	if err != nil {
		t.Fatalf("read the conformance-cluster workflow: %v", err)
	}
	var w conformanceWorkflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("parse the conformance-cluster workflow: %v", err)
	}
	// `on:` with an empty `workflow_dispatch:` decodes to a null node, which
	// the struct cannot tell from absent; read the keys raw as well.
	var raw map[string]any
	if err := yaml.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	return w, raw
}

// pinAssignment matches a line that SETS an agentgateway or Gateway API
// version pin, as hack/lib.sh (`: "${AGW_VERSION:=1.8.1}"`) and
// hack/conformance-cluster.sh (`AGW_VERSION="${AGW_VERSION:-1.4.1}"`) do, and
// not a line that only reads one, as hack/e2e.sh's
// `ASSAYD_E2E_AGW_VERSION="${AGW_VERSION}"` does.
var pinAssignment = regexp.MustCompile(`(?m)^\s*(?:export\s+)?(?::\s+"\$\{)?(?:SLICE_)?(?:AGW|GWAPI)_VERSION(?::=|=)`)

// matchesPath reports whether a GitHub Actions `paths` filter entry matches
// a repository-relative file. Only the two shapes this workflow uses are
// understood: an exact path, and a directory followed by `/**`.
func matchesPath(pattern, file string) bool {
	if dir, ok := strings.CutSuffix(pattern, "/**"); ok {
		return strings.HasPrefix(file, dir+"/")
	}
	return pattern == file
}

// #179, the owner's decision of 2026-12-12: the cluster conformance suite
// runs on a schedule, by hand, and on a pull request that changes a file
// carrying an agentgateway or Gateway API pin, or the suite itself.
func TestConformanceClusterRunsOnAScheduleAndOnPinChanges(t *testing.T) {
	w, raw := loadConformance(t)
	on, _ := raw["on"].(map[string]any)
	if len(w.On.Schedule) == 0 || w.On.Schedule[0]["cron"] == "" {
		t.Error("conformance-cluster.yml has no schedule; the suite would run only when someone remembers")
	}
	if _, ok := on["workflow_dispatch"]; !ok {
		t.Error("conformance-cluster.yml cannot be started by hand (no workflow_dispatch)")
	}

	// The intended filter, entry for entry. A sampled file would accept a
	// narrowed pattern (two named test files in place of test/conformance/**).
	want := []string{"hack/lib.sh", "hack/conformance-cluster.sh", "go.mod", "test/conformance/**",
		".github/workflows/conformance-cluster.yml"}
	for _, got := range w.On.PullRequest.Paths {
		if strings.HasPrefix(got, "!") {
			t.Errorf("conformance-cluster.yml's pull_request paths exclude %q; an exclusion can cancel a required entry", got)
		}
	}
	for _, p := range want {
		found := false
		for _, got := range w.On.PullRequest.Paths {
			found = found || got == p
		}
		if !found {
			t.Errorf("conformance-cluster.yml's pull_request paths lack %q (paths: %v)", p, w.On.PullRequest.Paths)
		}
	}

	// A backstop, not a discovery of every pin: a hack/ script that ASSIGNS
	// one in the forms used here (`: "${X:=…}"`, `X=…`, `export X=…`) must
	// also trigger the lane, so a pin moved to a new script is caught.
	var pinFiles []string
	scripts, err := filepath.Glob("../../hack/*.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range scripts {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if pinAssignment.Match(b) {
			pinFiles = append(pinFiles, "hack/"+filepath.Base(f))
		}
	}
	if len(pinFiles) < 2 {
		t.Fatalf("found pins in %v; hack/lib.sh and hack/conformance-cluster.sh both set them, so the scan is broken", pinFiles)
	}
	// go.mod pins sigs.k8s.io/gateway-api, which test/conformance checks
	// against hack/lib.sh; the suite and its vendored CRDs are under
	// test/conformance; and a change to the workflow should run it.
	required := append(pinFiles, "go.mod", "test/conformance/cluster_test.go",
		"test/conformance/testdata/agentgateway-crds-1.8.1.tgz", ".github/workflows/conformance-cluster.yml")
	for _, f := range required {
		matched := false
		for _, p := range w.On.PullRequest.Paths {
			matched = matched || matchesPath(p, f)
		}
		if !matched {
			t.Errorf("a pull request changing %s does not trigger conformance-cluster.yml (paths: %v)",
				f, w.On.PullRequest.Paths)
		}
	}
}

// The job runs the suite through the Makefile, as a developer does, and no
// script inlines an expression.
func TestConformanceClusterJobRunsTheSuite(t *testing.T) {
	w, _ := loadConformance(t)
	runs := 0
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if s.Run == "" {
				continue
			}
			exprs, err := expressions(s.Run)
			if err != nil {
				t.Errorf("%s/%s: %v", name, s.label(), err)
			}
			for _, e := range exprs {
				t.Errorf("%s/%s carries `${{ %s }}` in its script; pass it through `env:`", name, s.label(), e)
			}
			if regexp.MustCompile(`(?m)^\s*make conformance-cluster\s*$`).MatchString(s.Run) {
				runs++
				if continues(s.ContinueOnError) {
					t.Errorf("%s/%s sets continue-on-error, so a failing suite would read green", name, s.label())
				}
				if s.If != "" {
					t.Errorf("%s/%s has `if: %s`; the suite step must run whenever the job does", name, s.label(), s.If)
				}
			}
		}
		if j.If != "" {
			t.Errorf("job %s has `if: %s`; the suite must run whenever the workflow does", name, j.If)
		}
		if continues(j.ContinueOnError) {
			t.Errorf("job %s sets continue-on-error, so a failing suite would leave the workflow green", name)
		}
	}
	if runs != 1 {
		t.Errorf("conformance-cluster.yml runs `make conformance-cluster` %d times, want 1", runs)
	}
}

// The k3d binary is pinned by version and checksum in ci.yml; this workflow
// must install the same one, so the two cannot drift apart unnoticed.
func TestConformanceClusterInstallsCIsK3d(t *testing.T) {
	w, _ := loadConformance(t)
	b, err := os.ReadFile(ciWorkflowPath)
	if err != nil {
		t.Fatal(err)
	}
	var ci struct {
		Env map[string]string `yaml:"env"`
	}
	if err := yaml.Unmarshal(b, &ci); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"K3D_VERSION", "K3D_SHA256", "RUNNER_ARCH_SUFFIX"} {
		if ci.Env[k] == "" {
			t.Fatalf("ci.yml sets no %s; this test reads it there", k)
		}
		if w.Env[k] != ci.Env[k] {
			t.Errorf("conformance-cluster.yml sets %s=%q, ci.yml %q", k, w.Env[k], ci.Env[k])
		}
	}
}
