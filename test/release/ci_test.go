// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const ciWorkflowPath = "../../.github/workflows/ci.yml"

// loadCI reads and parses ci.yml, returning the raw YAML for the jobs section.
func loadCI(t *testing.T) ciWorkflow {
	t.Helper()
	b, err := os.ReadFile(ciWorkflowPath)
	if err != nil {
		t.Fatalf("read the ci workflow: %v", err)
	}
	var w ciWorkflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("parse the ci workflow: %v", err)
	}
	return w
}

type ciWorkflow struct {
	Jobs map[string]ciJob `yaml:"jobs"`
}

type ciJob struct {
	Name     string      `yaml:"name"`
	RunsOn   string      `yaml:"runs-on"`
	If       string      `yaml:"if"`
	Needs    yaml.Node   `yaml:"needs"`
	Steps    []ciStep    `yaml:"steps"`
	Outputs  yaml.Node   `yaml:"outputs"`
	Strategy jobStrategy `yaml:"strategy"`
}

type jobStrategy struct {
	Matrix jobMatrix `yaml:"matrix"`
}

type jobMatrix struct {
	Include []map[string]string `yaml:"include"`
}

// needsList returns the job's needs as a string slice.
func (j ciJob) needsList() []string {
	var out []string
	switch j.Needs.Kind {
	case 0:
	case yaml.ScalarNode:
		out = []string{j.Needs.Value}
	default:
		if err := j.Needs.Decode(&out); err != nil {
			return nil
		}
	}
	return out
}

type ciStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
}

// extractRunScript returns the run script from the step with the given name or id.
func extractRunScript(t *testing.T, steps []ciStep, nameOrID string) string {
	t.Helper()
	for _, s := range steps {
		if s.Name == nameOrID || s.ID == nameOrID {
			if s.Run == "" {
				t.Fatalf("step %q has no run script", nameOrID)
			}
			return s.Run
		}
	}
	t.Fatalf("no step with name or id %q", nameOrID)
	return ""
}

func TestStaticReleaseFixtureRunner(t *testing.T) {
	if got := loadCI(t).Jobs["static"].RunsOn; got != "ubuntu-24.04" {
		t.Errorf("static checks must use the ubuntu-24.04 release runner with GNU coreutils, got %q", got)
	}
}

// TestTheClassifierStep tests the changes job's classifier script against fixture git repos.
func TestTheClassifierStep(t *testing.T) {
	w := loadCI(t)
	changesJob, ok := w.Jobs["changes"]
	if !ok {
		t.Fatal("ci.yml has no `changes` job")
	}
	script := extractRunScript(t, changesJob.Steps, "classify")

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is required")
	}

	cases := []struct {
		name      string
		event     string
		files     []string // files to change in PR; "rename:old:new" for renames
		wantCode  string   // expected value of code output
		emptyDiff bool     // simulate empty diff
		diffFails bool     // simulate git diff failure
	}{
		{
			name:     "docs only",
			event:    "pull_request",
			files:    []string{"docs/designs/01-foo.md"},
			wantCode: "false",
		},
		{
			name:     "docs plus Makefile",
			event:    "pull_request",
			files:    []string{"docs/designs/01-foo.md", "Makefile"},
			wantCode: "true",
		},
		{
			name:     "rename internal to docs is code",
			event:    "pull_request",
			files:    []string{"rename:internal/x.go:docs/x.go"},
			wantCode: "true",
		},
		{
			name:     "root README.md only",
			event:    "pull_request",
			files:    []string{"README.md"},
			wantCode: "false",
		},
		{
			name:     "charts README is code",
			event:    "pull_request",
			files:    []string{"charts/assayd/README.md"},
			wantCode: "true",
		},
		{
			name:      "empty diff is code (fail closed)",
			event:     "pull_request",
			files:     []string{},
			emptyDiff: true,
			wantCode:  "true",
		},
		{
			name:     "push event is code",
			event:    "push",
			files:    []string{"docs/designs/01-foo.md"},
			wantCode: "true",
		},
		{
			name:     "test/docs is docs-only",
			event:    "pull_request",
			files:    []string{"test/docs/x_test.go"},
			wantCode: "false",
		},
		{
			name:     "test/e2e is code",
			event:    "pull_request",
			files:    []string{"test/e2e/x.go"},
			wantCode: "true",
		},
		{
			name:     "web directory is docs-only",
			event:    "pull_request",
			files:    []string{"web/docs/index.html"},
			wantCode: "false",
		},
		{
			name:      "diff failure is code (fail closed)",
			event:     "pull_request",
			files:     []string{"docs/x.md"},
			diffFails: true,
			wantCode:  "true",
		},
		{
			name:     "AGENTS.md at root is docs-only",
			event:    "pull_request",
			files:    []string{"AGENTS.md"},
			wantCode: "false",
		},
		{
			name:     "CLAUDE.md at root is docs-only",
			event:    "pull_request",
			files:    []string{"CLAUDE.md"},
			wantCode: "false",
		},
		{
			name:     "docs and test/docs combined is docs-only",
			event:    "pull_request",
			files:    []string{"docs/foo.md", "test/docs/bar_test.go", "CHANGELOG.md"},
			wantCode: "false",
		},
		{
			name:     "non-ASCII path in docs is docs-only",
			event:    "pull_request",
			files:    []string{"docs/café.md"},
			wantCode: "false",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo")
			out := filepath.Join(dir, "github_output")
			if err := os.WriteFile(out, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			// Create a git repo with a base commit, then a PR-head commit merged into it.
			// pull_request triggers check out the merge commit, so HEAD^1 is base.
			runGit := func(args ...string) {
				cmd := exec.Command("git", args...)
				cmd.Dir = repo
				cmd.Env = append(fixtureGitEnv(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=t@t.t",
					"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=t@t.t")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}

			// Initialize repo
			if err := os.MkdirAll(repo, 0o755); err != nil {
				t.Fatal(err)
			}
			runGit("init", "-b", "main")

			// Create base commit with a file
			baseFile := filepath.Join(repo, "base.txt")
			if err := os.WriteFile(baseFile, []byte("base"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Also create any files that will be renamed
			for _, f := range tc.files {
				if strings.HasPrefix(f, "rename:") {
					parts := strings.Split(f, ":")
					if len(parts) == 3 {
						oldPath := filepath.Join(repo, parts[1])
						if err := os.MkdirAll(filepath.Dir(oldPath), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(oldPath, []byte("content"), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			runGit("add", "-A")
			runGit("commit", "-m", "base")

			// Create PR branch with changes
			runGit("checkout", "-b", "pr")
			if tc.emptyDiff {
				// no changes, diff will be empty
			} else {
				for _, f := range tc.files {
					if strings.HasPrefix(f, "rename:") {
						parts := strings.Split(f, ":")
						if len(parts) == 3 {
							oldPath := filepath.Join(repo, parts[1])
							newPath := filepath.Join(repo, parts[2])
							if err := os.MkdirAll(filepath.Dir(newPath), 0o755); err != nil {
								t.Fatal(err)
							}
							runGit("mv", parts[1], parts[2])
							_ = oldPath // suppress unused warning
						}
					} else {
						path := filepath.Join(repo, f)
						if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, []byte("changed"), 0o644); err != nil {
							t.Fatal(err)
						}
						runGit("add", f)
					}
				}
			}
			if !tc.emptyDiff && len(tc.files) > 0 {
				runGit("commit", "-m", "pr changes")
			} else if tc.emptyDiff {
				// Create an empty commit to have something to merge
				runGit("commit", "--allow-empty", "-m", "empty")
			}

			// Switch back to main and merge PR branch to create merge commit
			runGit("checkout", "main")
			runGit("merge", "--no-ff", "pr", "-m", "merge pr")
			// Now HEAD is the merge commit, HEAD^1 is the base

			// Optionally break git diff
			var scriptToRun string
			if tc.diffFails {
				// Corrupt the repo to make git diff fail
				// Emit a NUL-terminated docs path before failing, so a script that
				// ignores diff's exit status would see docs-only output and say false.
				scriptToRun = "git() { if [ \"$1\" = \"diff\" ]; then printf 'docs/x.md\\0'; return 1; fi; command git \"$@\"; }; " + script
			} else {
				scriptToRun = script
			}

			cmd := exec.Command(bash, "-c", scriptToRun)
			cmd.Dir = repo
			cmd.Env = []string{
				"EVENT=" + tc.event,
				"GITHUB_OUTPUT=" + out,
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + os.Getenv("HOME"),
			}
			log, runErr := cmd.CombinedOutput()
			if runErr != nil {
				var exit *exec.ExitError
				if !errors.As(runErr, &exit) {
					t.Fatalf("script did not run: %v", runErr)
				}
				// Script exited non-zero; check if that's expected
				t.Logf("script output:\n%s", log)
				t.Fatalf("classifier script failed: %v", runErr)
			}

			written, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}

			// Parse output
			var gotCode string
			for _, line := range strings.Split(string(written), "\n") {
				if strings.HasPrefix(line, "code=") {
					gotCode = strings.TrimPrefix(line, "code=")
					break
				}
			}

			if gotCode != tc.wantCode {
				t.Errorf("code=%s, want %s\nscript output:\n%s", gotCode, tc.wantCode, log)
			}
		})
	}
}

// findStep returns the step with the given name or id, or nil if not found.
func findStep(steps []ciStep, nameOrID string) *ciStep {
	for i := range steps {
		if steps[i].Name == nameOrID || steps[i].ID == nameOrID {
			return &steps[i]
		}
	}
	return nil
}

// TestTheGateJob verifies the gate job structure and script behavior.
func TestTheGateJob(t *testing.T) {
	w := loadCI(t)
	gateJob, ok := w.Jobs["gate"]
	if !ok {
		t.Fatal("ci.yml has no `gate` job")
	}

	// Check the job name is exactly what branch protection requires
	if gateJob.Name != "build, vet, unit, envtest, chart" {
		t.Errorf("gate job name is %q, want %q", gateJob.Name, "build, vet, unit, envtest, chart")
	}

	// Check if: always()
	if gateJob.If != "always()" {
		t.Errorf("gate job if is %q, want %q", gateJob.If, "always()")
	}

	// Check needs includes the required jobs
	needs := gateJob.needsList()
	required := []string{"changes", "static", "race", "envtest"}
	for _, req := range required {
		found := false
		for _, n := range needs {
			if n == req {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("gate job needs does not include %q", req)
		}
	}

	// Find the check step and verify its env bindings match the expected expressions.
	// This catches mutations like STATIC_RESULT pointing at the wrong job's result.
	checkStep := findStep(gateJob.Steps, "check upstream jobs")
	if checkStep == nil {
		t.Fatal("gate job has no step named 'check upstream jobs'")
	}
	wantEnv := map[string]string{
		"CHANGES_RESULT": "${{ needs.changes.result }}",
		"STATIC_RESULT":  "${{ needs.static.result }}",
		"RACE_RESULT":    "${{ needs.race.result }}",
		"ENVTEST_RESULT": "${{ needs.envtest.result }}",
		"CODE":           "${{ needs.changes.outputs.code }}",
	}
	for k, want := range wantEnv {
		if got := checkStep.Env[k]; got != want {
			t.Errorf("gate step env %s is %q, want %q", k, got, want)
		}
	}
	if len(checkStep.Env) != len(wantEnv) {
		t.Errorf("gate step has %d env vars, want exactly %d", len(checkStep.Env), len(wantEnv))
	}

	// Extract and test the gate script
	script := checkStep.Run
	if script == "" {
		t.Fatal("gate step has no run script")
	}

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is required")
	}

	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{
			name: "all success",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "success",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: false,
		},
		{
			name: "static failure",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "failure",
				"RACE_RESULT":    "success",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: true,
		},
		{
			name: "race failure",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "failure",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: true,
		},
		{
			name: "race skipped with CODE=true fails",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "skipped",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: true,
		},
		{
			name: "race and envtest skipped with CODE=false passes",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "skipped",
				"ENVTEST_RESULT": "skipped",
				"CODE":           "false",
			},
			wantErr: false,
		},
		{
			name: "changes failure",
			env: map[string]string{
				"CHANGES_RESULT": "failure",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "success",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: true,
		},
		{
			name: "cancelled",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "cancelled",
				"RACE_RESULT":    "success",
				"ENVTEST_RESULT": "success",
				"CODE":           "true",
			},
			wantErr: true,
		},
		{
			name: "envtest failure",
			env: map[string]string{
				"CHANGES_RESULT": "success",
				"STATIC_RESULT":  "success",
				"RACE_RESULT":    "success",
				"ENVTEST_RESULT": "failure",
				"CODE":           "true",
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bash, "-c", script)
			var envList []string
			for k, v := range tc.env {
				envList = append(envList, k+"="+v)
			}
			envList = append(envList, "PATH="+os.Getenv("PATH"))
			cmd.Env = envList

			log, runErr := cmd.CombinedOutput()
			if tc.wantErr && runErr == nil {
				t.Errorf("expected failure, got success\noutput:\n%s", log)
			}
			if !tc.wantErr && runErr != nil {
				t.Errorf("expected success, got failure: %v\noutput:\n%s", runErr, log)
			}
		})
	}
}

// TestE2EJobSkipsStepsNotJob verifies that the e2e job skips via step conditions,
// not job-level if, so the matrix name is preserved.
func TestE2EJobSkipsStepsNotJob(t *testing.T) {
	w := loadCI(t)
	e2eJob, ok := w.Jobs["e2e"]
	if !ok {
		t.Fatal("ci.yml has no `e2e` job")
	}

	// Job should NOT have an if that skips it based on code
	// The job-level if, if any, should not reference needs.changes.outputs.code
	if strings.Contains(e2eJob.If, "needs.changes.outputs.code") {
		t.Error("e2e job has job-level if referencing needs.changes.outputs.code; " +
			"this would skip the job and leave the matrix name pending")
	}

	// Define the expected if conditions for each step.
	// The code check is required; distro-specific steps add their own condition.
	codeCheck := "needs.changes.outputs.code != 'false'"
	wantIf := map[string]string{
		// Steps with only the code check
		// Actions are keyed by name, without the pinned ref, so a Dependabot
		// bump of the SHA does not fail this test;
		// TestEveryActionIsPinnedToACommitSHA owns the pinning.
		"actions/checkout": codeCheck,
		"actions/setup-go": codeCheck,
		"e2e":              codeCheck,
		// Distro-specific steps
		"install k3d":              codeCheck + " && matrix.distro == 'k3d'",
		"create kind cluster":      codeCheck + " && matrix.distro == 'kind'",
		"operator logs on failure": "failure() && " + codeCheck,
	}

	seen := map[string]bool{}
	for _, step := range e2eJob.Steps {
		label := step.Name
		if label == "" {
			label, _, _ = strings.Cut(step.Uses, "@")
		}
		if label == "" {
			continue // skip unlabeled steps
		}

		seen[label] = true
		if label == "e2e" && strings.TrimSpace(step.Run) != "make e2e" {
			t.Errorf("e2e step runs %q, want exactly \"make e2e\"", step.Run)
		}
		want, known := wantIf[label]
		if !known {
			t.Errorf("e2e step %q is not in the expected set; add it to wantIf", label)
			continue
		}
		if step.If != want {
			t.Errorf("e2e step %q if is %q, want exactly %q", label, step.If, want)
		}
	}

	// Every expected step must be present: deleting `make e2e` would leave both
	// required matrix checks green without running e2e.
	for label := range wantIf {
		if !seen[label] {
			t.Errorf("e2e step %q is missing", label)
		}
	}

	// Job should still use a matrix that expands to k3d and kind
	if e2eJob.Name != "e2e (${{ matrix.distro }})" {
		t.Errorf("e2e job name is %q, want %q", e2eJob.Name, "e2e (${{ matrix.distro }})")
	}

	// Verify the matrix contains exactly k3d and kind
	var distros []string
	for _, inc := range e2eJob.Strategy.Matrix.Include {
		if d, ok := inc["distro"]; ok {
			distros = append(distros, d)
		}
	}
	if len(distros) != 2 || distros[0] != "k3d" || distros[1] != "kind" {
		t.Errorf("e2e matrix distros are %v, want [k3d kind]", distros)
	}
}

// TestNoNewInlineExpressionsInRunBlocks checks that no new ${{ }} expressions
// are added to run: blocks.
func TestNoNewInlineExpressionsInRunBlocks(t *testing.T) {
	w := loadCI(t)

	// Known expressions in run: blocks (from the original ci.yml).
	// These are in the e2e job's failure log step and existed before this change.
	allowedInRun := map[string]bool{
		`${{ matrix.distro }}`:  true,
		`${{ matrix.cluster }}`: true,
	}

	exprPattern := regexp.MustCompile(`\$\{\{[^}]+\}\}`)

	for jobName, job := range w.Jobs {
		for i, step := range job.Steps {
			if step.Run == "" {
				continue
			}
			matches := exprPattern.FindAllString(step.Run, -1)
			for _, m := range matches {
				if !allowedInRun[m] {
					label := step.Name
					if label == "" {
						label = step.ID
					}
					if label == "" {
						label = fmt.Sprintf("step %d", i)
					}
					t.Errorf("job %s step %q has inline expression %s in run: block; "+
						"pass through env: instead", jobName, label, m)
				}
			}
		}
	}
}

// TestRaceAndEnvtestSkipOnDocsOnly verifies race and envtest jobs have the
// correct if condition to skip on docs-only changes.
func TestRaceAndEnvtestSkipOnDocsOnly(t *testing.T) {
	w := loadCI(t)

	for _, jobName := range []string{"race", "envtest"} {
		job, ok := w.Jobs[jobName]
		if !ok {
			t.Fatalf("ci.yml has no %q job", jobName)
		}

		// Check needs includes changes
		needs := job.needsList()
		hasChanges := false
		for _, n := range needs {
			if n == "changes" {
				hasChanges = true
				break
			}
		}
		if !hasChanges {
			t.Errorf("%s job needs does not include 'changes'", jobName)
		}

		// Check if condition
		want := "needs.changes.outputs.code != 'false'"
		if job.If != want {
			t.Errorf("%s job if is %q, want %q", jobName, job.If, want)
		}
	}
}

// TestChangesJobOutputsCode verifies the changes job declares the code output
// and that it is wired exactly to the classify step's output (not hard-coded).
func TestChangesJobOutputsCode(t *testing.T) {
	w := loadCI(t)
	changesJob, ok := w.Jobs["changes"]
	if !ok {
		t.Fatal("ci.yml has no `changes` job")
	}

	// Check outputs - must be wired to the classify step, not hard-coded
	var outputs map[string]string
	if err := changesJob.Outputs.Decode(&outputs); err != nil {
		t.Fatalf("cannot decode changes job outputs: %v", err)
	}
	wantOutput := "${{ steps.classify.outputs.code }}"
	if got := outputs["code"]; got != wantOutput {
		t.Errorf("changes job output 'code' is %q, want %q", got, wantOutput)
	}
}

// fixtureGitEnv is the environment for git commands run against a fixture
// repository: the caller's, minus every GIT_* variable, with global and system
// config disabled. Run under a hook or a tool that exports GIT_DIR or
// GIT_WORK_TREE, an inherited variable points git at the enclosing repository,
// so a fixture's `git init` and commits land there instead of in the temp dir.
// A user's own config (commit signing, hooks) must not reach the fixture either.
func fixtureGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
}

// TestTheClassifierFixtureLeavesAnInheritedGitDirAlone runs the classifier
// cases with GIT_DIR pointing at a scratch repository and requires that
// repository's refs and config to be unchanged. Without fixtureGitEnv the
// fixture's commits and identity landed in whatever GIT_DIR named.
func TestTheClassifierFixtureLeavesAnInheritedGitDirAlone(t *testing.T) {
	target := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = fixtureGitEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q", target)
	snapshot := func() string {
		cfg, err := os.ReadFile(filepath.Join(target, ".git", "config"))
		if err != nil {
			t.Fatal(err)
		}
		return string(cfg) + "\n--\n" + git("-C", target, "for-each-ref")
	}
	before := snapshot()
	t.Setenv("GIT_DIR", filepath.Join(target, ".git"))
	TestTheClassifierStep(t)
	if after := snapshot(); after != before {
		t.Errorf("the classifier fixture changed the repository GIT_DIR named:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// TestEveryActionIsPinnedToACommitSHA requires every `uses:` in every workflow,
// at job level (a reusable workflow) and step level, to name a full 40-hex
// commit SHA (a local `./` action excepted), so a tag that is later repointed
// cannot change what CI runs. The workflows are decoded as YAML, so quoting
// and flow style do not matter.
func TestEveryActionIsPinnedToACommitSHA(t *testing.T) {
	dir := filepath.Dir(ciWorkflowPath)
	var files []string
	for _, ext := range []string{"*.yml", "*.yaml"} {
		m, err := filepath.Glob(filepath.Join(dir, ext))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Fatal("no workflows found")
	}
	pinned := regexp.MustCompile(`@[0-9a-f]{40}$`)
	n := 0
	check := func(file, where string, v any) {
		ref, ok := v.(string)
		if !ok {
			return
		}
		n++
		if strings.HasPrefix(ref, "./") {
			return
		}
		if !pinned.MatchString(ref) {
			t.Errorf("%s %s: `uses: %s` is not pinned to a full commit SHA", filepath.Base(file), where, ref)
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]map[string]any `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(b, &wf); err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for name, job := range wf.Jobs {
			check(f, "job "+name, job["uses"])
			steps, _ := job["steps"].([]any)
			for i, st := range steps {
				if m, ok := st.(map[string]any); ok {
					check(f, fmt.Sprintf("job %s step %d", name, i), m["uses"])
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("found no `uses:` in any workflow; the decoder no longer matches them")
	}
}
