// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Read the scheduled workflow's actual command and dry-run its Make target.
// This checks the entire flag handoff without running the long API-server suite.
func TestScheduledEnvtestShowsProgress(t *testing.T) {
	raw, err := os.ReadFile(repoRoot + "/.github/workflows/envtest-rerun.yml")
	if err != nil {
		t.Fatal(err)
	}
	// The dry-run model below intentionally inherits the ordinary runner's
	// shell and environment, not arbitrary workflow overrides. Require this
	// supported execution shape at every scope that can override those defaults.
	type ExecutionOverrides struct {
		Env              yaml.Node
		Defaults         yaml.Node
		Shell            yaml.Node
		WorkingDirectory yaml.Node `yaml:"working-directory"`
	}
	noOverrides := func(scope string, overrides ExecutionOverrides) {
		t.Helper()
		if overrides.Env.Kind != 0 || overrides.Defaults.Kind != 0 ||
			overrides.Shell.Kind != 0 || overrides.WorkingDirectory.Kind != 0 {
			t.Fatalf("scheduled envtest %s must not override env, defaults, shell or working directory", scope)
		}
	}
	var workflow struct {
		ExecutionOverrides `yaml:",inline"`
		Jobs               map[string]struct {
			ExecutionOverrides `yaml:",inline"`
			Timeout            int       `yaml:"timeout-minutes"`
			Condition          yaml.Node `yaml:"if"`
			Steps              []struct {
				ExecutionOverrides `yaml:",inline"`
				Run                string
				Condition          yaml.Node `yaml:"if"`
			}
		}
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	noOverrides("workflow", workflow.ExecutionOverrides)
	job := workflow.Jobs["envtest-rerun"]
	noOverrides("job", job.ExecutionOverrides)
	if job.Timeout != 105 {
		t.Fatalf("scheduled job timeout = %d, want 105 minutes", job.Timeout)
	}
	if job.Condition.Kind != 0 {
		t.Fatal("scheduled envtest job must be unconditional")
	}
	var repeat []string
	for _, step := range job.Steps {
		if fields := strings.Fields(step.Run); len(fields) >= 2 && fields[0] == "make" && fields[1] == "envtest" {
			if repeat != nil {
				t.Fatal("scheduled workflow has multiple envtest invocations")
			}
			noOverrides("step", step.ExecutionOverrides)
			if step.Condition.Kind != 0 {
				t.Fatal("scheduled envtest step must be unconditional")
			}
			// The real workflow must invoke Make, not dry-run it. The
			// validator adds its own -n below, so successful expansion alone
			// cannot distinguish an actual run from a workflow containing -n.
			const wantRun = "make envtest ENVTEST_COUNT=3 ENVTEST_TIMEOUT=90m ENVTEST_VERBOSE=true"
			if strings.TrimSpace(step.Run) != wantRun {
				t.Fatalf("scheduled workflow command = %q, want %q", step.Run, wantRun)
			}
			repeat = fields[1:]
		}
	}
	if repeat == nil {
		t.Fatal("scheduled workflow does not invoke make envtest")
	}
	// The ordinary required CI lane has a separate aggregate budget after
	// the post-#430 main run timed out near the end. Read its actual Make
	// invocation too: neither local defaults nor the repeat lane should move.
	raw, err = os.ReadFile(repoRoot + "/.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var ci struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string
			}
		}
	}
	if err := yaml.Unmarshal(raw, &ci); err != nil {
		t.Fatal(err)
	}
	var required []string
	for _, step := range ci.Jobs["envtest"].Steps {
		if fields := strings.Fields(step.Run); len(fields) >= 2 && fields[0] == "make" && fields[1] == "envtest" {
			const wantRun = "make envtest ENVTEST_TIMEOUT=35m"
			if required != nil || strings.TrimSpace(step.Run) != wantRun {
				t.Fatalf("ordinary CI must invoke %q once, got %q", wantRun, step.Run)
			}
			required = fields[1:]
		}
	}
	if required == nil {
		t.Fatal("ordinary CI does not invoke make envtest")
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"scheduled", repeat, "go test ./test/envtest/... -count=3 -timeout=90m -v=true"},
		{"required-ci", required, "go test ./test/envtest/... -count=1 -timeout=35m"},
		{"default", []string{"envtest"}, "go test ./test/envtest/... -count=1 -timeout=30m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("make", append([]string{"-n", "--no-print-directory"}, tc.args...)...)
			cmd.Dir = repoRoot
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				switch key {
				case "MAKEFLAGS", "MFLAGS", "MAKEOVERRIDES", "GNUMAKEFLAGS", "ENVTEST_COUNT", "ENVTEST_TIMEOUT", "ENVTEST_VERBOSE":
					continue
				}
				cmd.Env = append(cmd.Env, entry)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make dry run: %v\n%s", err, out)
			}
			// The dry run may also print the setup-envtest install recipe. The
			// last line must be the actual envtest command, not merely end in its
			// text (a short-circuit prefix could skip go test).
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			command := regexp.MustCompile(`^KUBEBUILDER_ASSETS="\$\([-[:alnum:]_./]+ use [-[:alnum:]_.]+ -p path\)" ` + regexp.QuoteMeta(tc.want) + `$`)
			if !command.MatchString(lines[len(lines)-1]) || strings.Count(string(out), "go test ./test/envtest/...") != 1 {
				t.Errorf("want one envtest invocation with %q and the assets assignment, got:\n%s", tc.want, out)
			}
		})
	}
}
