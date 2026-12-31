// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package release exercises the actual release workflows without publishing:
// a dispatch can publish packages only for its own tag, and only the
// same-run verified artifacts may become a GitHub Release.
//
// Neither publisher's checkout takes a `ref:`, so both build github.sha, the
// commit of the ref the run was started from, while the
// version string comes from the `tag` input. A dispatch of `tag: v0.4.1` from
// main once could publish main's code as 0.4.1, signed and attested, and every
// downstream verification passed. The `version` step now refuses that run.
// These tests read the workflow file itself, run that step's own script, and
// check that nothing after it can publish once it has failed. Without them,
// deleting its `exit 1`, moving it below `push`, or adding `if: always()` to
// a signing step would all leave CI green.
//
// What this does NOT prove: that GitHub evaluates the three `${{ }}`
// expressions the way evaluate() below does. The step's `env:` is held to
// exactly those three expressions so the gap stays that narrow. It also proves
// nothing about a dispatch from a ref whose release.yml predates the guard:
// GitHub runs the file on the dispatched ref, and this test reads the one in
// this checkout.
//
// It reads the rules GitHub documents for skipping: a step or job whose `if:`
// has no status function gets an implicit success(), and a job is skipped when
// a job it needs has failed. Every job other than `image` must therefore need
// `image`, even one that would publish nothing.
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

const workflowPath = "../../.github/workflows/release.yml"

type step struct {
	ID               string            `yaml:"id"`
	Name             string            `yaml:"name"`
	Uses             string            `yaml:"uses"`
	If               string            `yaml:"if"`
	Env              map[string]string `yaml:"env"`
	Run              string            `yaml:"run"`
	Shell            string            `yaml:"shell"`
	WorkingDirectory string            `yaml:"working-directory"`
	With             map[string]any    `yaml:"with"`
	ContinueOnError  yaml.Node         `yaml:"continue-on-error"`
}

// defaults is the `defaults:` block a workflow or a job may carry; only its
// execution context matters here.
type defaults struct {
	Run struct {
		Shell            string `yaml:"shell"`
		WorkingDirectory string `yaml:"working-directory"`
	} `yaml:"run"`
}

// continues reports whether a `continue-on-error:` is set to anything but
// absent or a literal false. An expression counts: it may be true at run time.
func continues(n yaml.Node) bool {
	return n.Kind != 0 && !(n.Kind == yaml.ScalarNode && n.Value == "false")
}

func (s step) label() string {
	for _, v := range []string{s.ID, s.Name, s.Uses} {
		if v != "" {
			return v
		}
	}
	return "(unnamed step)"
}

type job struct {
	Env             map[string]string
	If              string
	Needs           []string
	Steps           []step
	Outputs         map[string]string
	Permissions     map[string]string
	Defaults        defaults
	ContinueOnError yaml.Node
	Uses            string
	With            map[string]string
	Secrets         yaml.Node
	RunsOn          string
	TimeoutMinutes  int
	Strategy        struct {
		FailFast *bool `yaml:"fail-fast"`
		Matrix   struct {
			Include []map[string]string `yaml:"include"`
		} `yaml:"matrix"`
	}
}

// UnmarshalYAML accepts `needs:` as a string or a list, as GitHub does.
func (j *job) UnmarshalYAML(n *yaml.Node) error {
	var raw struct {
		Env             map[string]string `yaml:"env"`
		If              string            `yaml:"if"`
		Needs           yaml.Node         `yaml:"needs"`
		Steps           []step            `yaml:"steps"`
		Outputs         map[string]string `yaml:"outputs"`
		Permissions     map[string]string `yaml:"permissions"`
		Defaults        defaults          `yaml:"defaults"`
		ContinueOnError yaml.Node         `yaml:"continue-on-error"`
		Uses            string            `yaml:"uses"`
		With            map[string]string `yaml:"with"`
		Secrets         yaml.Node         `yaml:"secrets"`
		RunsOn          string            `yaml:"runs-on"`
		TimeoutMinutes  int               `yaml:"timeout-minutes"`
		Strategy        yaml.Node         `yaml:"strategy"`
	}
	if err := n.Decode(&raw); err != nil {
		return err
	}
	j.Env = raw.Env
	j.If, j.Steps, j.Defaults, j.ContinueOnError = raw.If, raw.Steps, raw.Defaults, raw.ContinueOnError
	j.Outputs, j.Permissions = raw.Outputs, raw.Permissions
	j.Uses, j.With, j.Secrets, j.RunsOn, j.TimeoutMinutes = raw.Uses, raw.With, raw.Secrets, raw.RunsOn, raw.TimeoutMinutes
	if raw.Strategy.Kind != 0 {
		if err := raw.Strategy.Decode(&j.Strategy); err != nil {
			return err
		}
	}
	switch raw.Needs.Kind {
	case 0:
	case yaml.ScalarNode:
		j.Needs = []string{raw.Needs.Value}
	default:
		if err := raw.Needs.Decode(&j.Needs); err != nil {
			return err
		}
	}
	return nil
}

type workflow struct {
	Env         map[string]string         `yaml:"env"`
	Defaults    defaults                  `yaml:"defaults"`
	Jobs        map[string]job            `yaml:"jobs"`
	Permissions map[string]string         `yaml:"permissions"`
	On          map[string]map[string]any `yaml:"on"`
	Concurrency struct {
		Group            string    `yaml:"group"`
		CancelInProgress yaml.Node `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

func loadWorkflow(t *testing.T, path string) workflow {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the release workflow: %v", err)
	}
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("parse the release workflow: %v", err)
	}
	return w
}

func load(t *testing.T) workflow {
	t.Helper()
	w := loadWorkflow(t, workflowPath)
	if _, ok := w.Jobs["image"]; !ok {
		t.Fatal("release.yml has no `image` job; these tests are written against it")
	}
	return w
}

// versionStep returns the image job's `version` step and its index. It fails
// the test unless the step exists, has a script, and that script contains the
// refusal. A missing or empty script once made every case of a hand-run
// version of this check pass: the extraction tool was not installed, it
// produced an empty file, and bash ran nothing and exited 0.
func versionStep(t *testing.T, w workflow) (step, int) {
	t.Helper()
	for i, s := range w.Jobs["image"].Steps {
		if s.ID == "version" {
			if strings.TrimSpace(s.Run) == "" {
				t.Fatal("the `version` step has no script; every case below would pass vacuously")
			}
			for _, want := range []string{`"refs/tags/${TAG}"`, "exit 1"} {
				if !strings.Contains(s.Run, want) {
					t.Fatalf("the `version` step's script no longer contains %q, so it cannot "+
						"refuse a dispatch from the wrong ref:\n%s", want, s.Run)
				}
			}
			if continues(s.ContinueOnError) {
				t.Fatalf("the `version` step sets `continue-on-error: %s`, so its refusal "+
					"does not fail the job and every step after it runs", s.ContinueOnError.Value)
			}
			// These tests run the script under bash; a run under another shell
			// is a run they did not test.
			for where, sh := range map[string]string{
				"the step's `shell:`":         s.Shell,
				"the image job's `defaults:`": w.Jobs["image"].Defaults.Run.Shell,
				"the workflow's `defaults:`":  w.Defaults.Run.Shell,
			} {
				if sh != "" && sh != "bash" {
					t.Fatalf("%s is %q; the version step is tested under bash only", where, sh)
				}
			}
			return s, i
		}
	}
	t.Fatal("the image job has no step with `id: version`")
	return step{}, -1
}

// The step's env, exactly. evaluate() below knows these three expressions and
// nothing else, so a fourth, or a changed one, must fail here rather than be
// silently mis-evaluated.
var wantEnv = map[string]string{
	"EVENT": "${{ github.event_name }}",
	"REF":   "${{ github.ref }}",
	"TAG":   "${{ github.event.inputs.tag }}",
}

type trigger struct {
	event string // github.event_name
	ref   string // github.ref
	input string // github.event.inputs.tag; "" when the event has no inputs
}

// evaluate resolves the step's env the way GitHub does. On a push the absent
// input is empty; the step derives the tag from the pushed ref.
func evaluate(t *testing.T, env map[string]string, tr trigger) []string {
	t.Helper()
	var out []string
	for k, expr := range env {
		var v string
		switch expr {
		case "${{ github.event_name }}":
			v = tr.event
		case "${{ github.ref }}":
			v = tr.ref
		case "${{ github.event.inputs.tag }}":
			v = tr.input
		default:
			t.Fatalf("cannot evaluate %s: %s", k, expr)
		}
		out = append(out, k+"="+v)
	}
	return out
}

func TestTheVersionStepPublishesOnlyTheTagItWasStartedFrom(t *testing.T) {
	w := load(t)
	s, _ := versionStep(t, w)
	if len(s.Env) != len(wantEnv) {
		t.Fatalf("the `version` step's env is %v, want exactly %v", s.Env, wantEnv)
	}
	for k, v := range wantEnv {
		if s.Env[k] != v {
			t.Fatalf("the `version` step's env %s is %q, want %q", k, s.Env[k], v)
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is required: the step runs under bash on the runner")
	}

	cases := []struct {
		name    string
		tr      trigger
		publish bool
		version string
	}{
		{"a tag push", trigger{"push", "refs/tags/v0.4.1", ""}, true, "0.4.1"},
		{"a dispatch from the tag it names", trigger{"workflow_dispatch", "refs/tags/v0.4.1", "v0.4.1"}, true, "0.4.1"},
		{"a dispatch from main naming a tag", trigger{"workflow_dispatch", "refs/heads/main", "v0.4.1"}, false, ""},
		{"a dispatch from another tag", trigger{"workflow_dispatch", "refs/tags/v0.4.0", "v0.4.1"}, false, ""},
		{"a dispatch with blank input", trigger{"workflow_dispatch", "refs/tags/v0.4.1", ""}, false, ""},
		{"a dispatch with differently cased input", trigger{"workflow_dispatch", "refs/tags/v0.8.0-rc.1", "v0.8.0-RC.1"}, false, ""},
		{"a push cannot be a branch", trigger{"push", "refs/heads/v0.4.1", ""}, false, ""},
		{"tag has a leading zero", trigger{"push", "refs/tags/v0.08.0", ""}, false, ""},
		{"tag has a leading zero in the candidate number", trigger{"push", "refs/tags/v0.8.0-rc.01", ""}, false, ""},
		{"tag has unsupported suffix", trigger{"push", "refs/tags/v0.8.0-beta.1", ""}, false, ""},
		{"a dispatch from a BRANCH named like the tag", trigger{"workflow_dispatch", "refs/heads/v0.4.1", "v0.4.1"}, false, ""},
		{"a dispatch whose input drops the v", trigger{"workflow_dispatch", "refs/tags/v0.4.1", "0.4.1"}, false, ""},
		{"a dispatch whose input carries a newline", trigger{"workflow_dispatch", "refs/tags/v0.4.1", "v0.4.1\nversion=9.9.9"}, false, ""},
		{"a dispatch whose input carries shell", trigger{"workflow_dispatch", "refs/heads/main", `v1"; touch PWNED; echo "`}, false, ""},
		{"a push of a release candidate", trigger{"push", "refs/tags/v0.7.0-rc.1", ""}, true, "0.7.0-rc.1"},
		{"a dispatch from a tag with no v", trigger{"workflow_dispatch", "refs/tags/0.7.0", "0.7.0"}, false, ""},
		{"a push of a v tag that is not a version", trigger{"push", "refs/tags/vnext", ""}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := releaseFixture(t)
			out := filepath.Join(dir, "github_output")
			if err := os.WriteFile(out, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bash, "-c", s.Run)
			cmd.Dir = dir
			cmd.Env = append(evaluate(t, s.Env, c.tr), "GITHUB_OUTPUT="+out, "PATH="+os.Getenv("PATH"))
			log, runErr := cmd.CombinedOutput()
			written, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "PWNED")); err == nil {
				t.Fatalf("the input ran as shell:\n%s", log)
			}
			var exit *exec.ExitError
			switch {
			case c.publish && runErr != nil:
				t.Fatalf("refused a run that must publish: %v\n%s", runErr, log)
			case c.publish && string(written) != "version="+c.version+"\n":
				t.Fatalf("wrote %q to GITHUB_OUTPUT, want %q", written, "version="+c.version+"\n")
			case !c.publish && runErr == nil:
				t.Fatalf("published a dispatch not started from refs/tags/<input>; wrote %q\n%s", written, log)
			case !c.publish && !errors.As(runErr, &exit):
				t.Fatalf("the step did not run at all, so its refusal proves nothing: %v", runErr)
			case !c.publish && len(written) != 0:
				t.Fatalf("refused, but still wrote %q to GITHUB_OUTPUT", written)
			case !c.publish && strings.Count(strings.TrimRight(string(log), "\n"), "\n") != 0:
				t.Fatalf("the refusal spans more than one line, so ::error:: carries only its first:\n%s", log)
			case !c.publish && !strings.HasPrefix(string(log), "::error::"):
				t.Fatalf("refused without an ::error:: annotation:\n%s", log)
			}
		})
	}
}

// statusFunc matches GitHub's status-check functions, case-insensitively as
// GitHub reads them, so `!cancelled()` and `Always()` count. An `if:` without one
// gets an implicit success(), so the step is skipped once the version step
// has failed. Do not let an explicit status function override that policy.
var statusFunc = regexp.MustCompile(`(?i)\b(always|failure|cancelled|success)\s*\(`)

func TestNothingIsPublishedAfterTheVersionStepRefuses(t *testing.T) {
	w := load(t)
	steps := w.Jobs["image"].Steps
	_, vi := versionStep(t, w)

	for i, s := range steps[:vi] {
		if !strings.HasPrefix(s.Uses, "actions/checkout@") {
			t.Errorf("step %d (%s) runs BEFORE the version step; only checkout may", i, s.label())
		}
	}
	pushSeen := false
	for _, s := range steps[vi+1:] {
		if s.ID == "push" {
			pushSeen = true
		}
		if statusFunc.MatchString(s.If) || continues(s.ContinueOnError) {
			t.Errorf("step %q can mask or run after a failed version or pre-push check", s.label())
		}
	}
	if !pushSeen {
		t.Error("no step with `id: push` follows the version step")
	}

	// Every OTHER job, not just `chart`: a job added later that signs or
	// pushes must also be skipped when the image job fails. It is, only if it
	// needs `image` directly and its `if:` carries no status function, since
	// any status function (`always()`, `!cancelled()`, `failure()`,
	// `success() || …`) can run it after a failed need.
	if _, ok := w.Jobs["chart"]; !ok {
		t.Fatal("release.yml has no `chart` job")
	}
	for name, j := range w.Jobs {
		if name == "image" {
			continue
		}
		needsImage := false
		for _, n := range j.Needs {
			needsImage = needsImage || n == "image"
		}
		if !needsImage {
			t.Errorf("job %q needs %v, not `image`, so it runs whether or not the version step refused", name, j.Needs)
		}
		if statusFunc.MatchString(j.If) {
			t.Errorf("job %q has `if: %s`, which can run it after the image job has failed", name, j.If)
		}
	}
	// A refusal must fail the image job, or the jobs that need it run anyway.
	if continues(w.Jobs["image"].ContinueOnError) {
		t.Errorf("the image job sets `continue-on-error`, so a refused run does not fail it")
	}
}

// allowedInRun is every expression a `run:` script may carry, and it is an
// ALLOWLIST: inside a script, `${{ }}` is substituted as TEXT before the shell
// parses it, so anything a person or a tag name can choose must arrive through
// `env:`. A denylist of names had holes — `format('{0}', inputs.tag)`,
// `github.event.inputs['tag']`, `toJSON(github.event.inputs)`,
// `github.event.ref`, `needs.image.outputs['version']`, or an input routed
// through `env:` and back in as `env.T` all passed it. None of the four here
// is chosen by whoever starts or tags a release: the token is GitHub's, the
// actor and repository are GitHub account and repository names, and the
// digest is the registry's `sha256:` answer to the push.
var allowedInRun = map[string]bool{
	"secrets.GITHUB_TOKEN":      true,
	"github.actor":              true,
	"github.repository":         true,
	"steps.push.outputs.digest": true,
}

// expressions returns the inside of every `${{ … }}` in s, trimmed. It reads
// the expression grammar's single-quoted strings, where a doubled quote is
// an escaped one, so a `}}` inside a string literal does not end the
// expression. An unterminated `${{` is an error: GitHub would reject it, and
// this must not skip it.
func expressions(s string) ([]string, error) {
	var out []string
	for {
		i := strings.Index(s, "${{")
		if i < 0 {
			return out, nil
		}
		s = s[i+3:]
		end, inString := -1, false
		for k := 0; k < len(s); k++ {
			switch {
			case s[k] == '\'' && inString && k+1 < len(s) && s[k+1] == '\'':
				k++
			case s[k] == '\'':
				inString = !inString
			case !inString && strings.HasPrefix(s[k:], "}}"):
				end = k
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return nil, fmt.Errorf("unterminated ${{ in %q", s)
		}
		out = append(out, strings.TrimSpace(s[:end]))
		s = s[end+2:]
	}
}

func TestNoRunScriptCarriesAnExpressionOutsideTheAllowlist(t *testing.T) {
	w := load(t)
	v := loadWorkflow(t, verifierWorkflowPath)
	for name, j := range v.Jobs {
		for _, s := range j.Steps {
			if e, err := expressions(s.Run); err != nil || len(e) != 0 {
				t.Errorf("verifier %s/%s: pass expressions through env, never through shell text: %v, %v", name, s.label(), e, err)
			}
		}
	}
	seen := 0
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			exprs, err := expressions(s.Run)
			if err != nil {
				t.Errorf("%s/%s: %v", name, s.label(), err)
				continue
			}
			for _, e := range exprs {
				seen++
				if !allowedInRun[e] {
					t.Errorf("%s/%s carries `${{ %s }}` in its script. Pass it through `env:` "+
						"and read it as a shell variable; only %v may be inlined", name, s.label(), e, allowedInRun)
				}
			}
		}
	}
	// Vacuity guard: the file inlines the allowed four today. If the parser
	// ever found nothing, this test would pass on any script.
	if seen == 0 {
		t.Fatal("found no `${{ }}` in any run: script; the parser is broken, since release.yml has several")
	}
}

// TestEveryCheckoutBuildsTheCommitThatTriggeredTheRun pins the premise the
// version step's guard rests on. The guard compares github.ref with the tag
// input, and that comparison says something about the published code only
// because every checkout builds github.sha, the commit on that ref, which is
// what actions/checkout does when it is given no `ref:`. A checkout given a
// `ref:` (or a `repository:`) builds something else: `ref: main` would publish
// main under whatever tag the run was started from, which is the hazard the
// guard exists to close, with the guard still passing.
func TestEveryCheckoutBuildsTheCommitThatTriggeredTheRun(t *testing.T) {
	w := load(t)
	checkouts := make(map[string][]int)
	for name, j := range w.Jobs {
		for i, s := range j.Steps {
			if !strings.HasPrefix(s.Uses, "actions/checkout@") {
				continue
			}
			checkouts[name] = append(checkouts[name], i)
			for _, key := range []string{"ref", "repository"} {
				if v, ok := s.With[key]; ok {
					t.Errorf("job %q: checkout sets `%s: %v`; every checkout must build "+
						"github.sha, the commit the run was started from, or the version "+
						"step's ref check no longer describes what is published", name, key, v)
				}
			}
		}
	}
	// The read-only record job also checks out. Counting across jobs let a
	// publisher lose its checkout without tripping the guard.
	for _, name := range []string{"image", "chart"} {
		t.Run(name, func(t *testing.T) {
			indices := checkouts[name]
			if len(indices) != 1 {
				t.Fatalf("expected exactly one checkout in %s, found %d", name, len(indices))
			}
			j := w.Jobs[name]
			at := indices[0]
			if s := j.Steps[at]; s.If != "" || continues(s.ContinueOnError) {
				t.Errorf("%s checkout must succeed before the publisher can proceed", name)
			}
			labels := []string{"version", "push"}
			if name == "chart" {
				labels = []string{"pin the chart to the published digest", "package and push"}
			}
			for _, label := range labels {
				if _, usesFiles := releaseStep(t, j, label); usesFiles <= at {
					t.Errorf("%s checkout must precede %q, which reads the checkout", name, label)
				}
			}
		})
	}
}

// #184: every cosign verification the release runs requires the exact
// identity of this workflow at the tag of the version it publishes, which is
// the identity docs/supply-chain.md tells a consumer to verify. A
// start-anchored regexp, as these steps used before, matches any ref, so it
// would pass a run that published another ref's code under the tag's name.
//
// Each verify step's own script runs against a stub cosign that records its
// arguments. Its env and its inline expressions are evaluated for a release
// of v0.7.0-rc.1 from that tag.
func TestEveryVerificationRequiresTheExactTagIdentity(t *testing.T) {
	for _, version := range []string{"0.7.0-rc.1", "1.2.3"} {
		t.Run(version, func(t *testing.T) { verificationsFor(t, version) })
	}
}

func verificationsFor(t *testing.T, version string) {
	w := load(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal("bash is required: the steps run under bash on the runner")
	}
	const (
		repo        = "Quinyte/assayd"
		issuer      = "https://token.actions.githubusercontent.com"
		image       = "ghcr.io/quinyte/assayd-operator@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		chartDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		chart       = "ghcr.io/quinyte/charts/assayd@" + chartDigest
	)
	want := "https://github.com/" + repo + "/.github/workflows/release.yml@refs/tags/v" + version
	// The expressions a verify step may use, and their values for that run.
	// Anything else, github.ref included, fails here: the identity must come
	// from the version being published.
	values := map[string]string{
		"github.repository":             repo,
		"steps.version.outputs.version": version,
		"needs.image.outputs.version":   version,
		"steps.push.outputs.digest":     strings.TrimPrefix(image, "ghcr.io/quinyte/assayd-operator@"),
	}
	substitute := func(t *testing.T, where, s string) string {
		t.Helper()
		exprs, err := expressions(s)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		for _, e := range exprs {
			v, ok := values[e]
			if !ok {
				t.Fatalf("%s uses `${{ %s }}`, which this test cannot evaluate; a verify step's "+
					"identity must come from the published version, not the run's ref", where, e)
			}
			s = regexp.MustCompile(`\$\{\{\s*`+regexp.QuoteMeta(e)+`\s*\}\}`).ReplaceAllLiteralString(s, v)
		}
		return s
	}

	// Each artifact's check, exactly: the subcommand, the attestation type
	// where there is one, and the digest it verifies.
	wantCalls := map[string][]string{
		"image": {"verify " + image, "verify-attestation spdxjson " + image},
		"chart": {"verify " + chart},
	}
	gotCalls := map[string][]string{}
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if !strings.Contains(s.Run, "cosign verify") {
				continue
			}
			where := name + "/" + s.label()
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			stub := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\037' \"$a\"; done >> '" + calls + "'\necho >> '" + calls + "'\n"
			if err := os.WriteFile(filepath.Join(dir, "cosign"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			// The chart job reads the digest helm push reported from /tmp;
			// point it at this test's directory instead.
			if err := os.WriteFile(filepath.Join(dir, "chart.digest"), []byte(chartDigest+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			env := []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "REGISTRY=ghcr.io",
				"IMAGE_NAME=quinyte/assayd-operator", "CHART_NAME=quinyte/charts/assayd"}
			for k, v := range s.Env {
				env = append(env, k+"="+substitute(t, where+" env "+k, v))
			}
			script := strings.ReplaceAll(substitute(t, where, s.Run), "/tmp/chart.digest", "./chart.digest")
			cmd := exec.Command(bash, "-c", script)
			cmd.Dir = dir
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s did not run against the stub: %v\n%s", where, err, out)
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatalf("%s never called cosign: %v", where, err)
			}
			for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
				args := strings.Split(strings.TrimSuffix(line, "\x1f"), "\x1f")
				if len(args) == 0 || !strings.HasPrefix(args[0], "verify") {
					continue
				}
				flags := map[string][]string{}
				for i := 1; i < len(args)-1; i++ {
					if strings.HasPrefix(args[i], "--") {
						flags[args[i]] = append(flags[args[i]], args[i+1])
						i++
					}
				}
				key := args[0]
				if typ := flags["--type"]; len(typ) > 0 {
					key += " " + strings.Join(typ, ",")
				}
				key += " " + args[len(args)-1]
				gotCalls[name] = append(gotCalls[name], key)
				if r := flags["--certificate-identity-regexp"]; len(r) > 0 {
					t.Errorf("%s: cosign %s accepts any identity matching %q; it must require exactly %s",
						where, args[0], r, want)
				}
				if id := flags["--certificate-identity"]; len(id) != 1 || id[0] != want {
					t.Errorf("%s: cosign %s verifies identity %q, want exactly %q", where, args[0], id, want)
				}
				if iss := flags["--certificate-oidc-issuer"]; len(iss) != 1 || iss[0] != issuer {
					t.Errorf("%s: cosign %s verifies issuer %q, want %q", where, args[0], iss, issuer)
				}
			}
		}
	}
	for job, want := range wantCalls {
		if strings.Join(gotCalls[job], " | ") != strings.Join(want, " | ") {
			t.Errorf("the %s job's verifications are %q, want exactly %q", job, gotCalls[job], want)
		}
	}
	for job := range gotCalls {
		if _, ok := wantCalls[job]; !ok {
			t.Errorf("job %s runs cosign verify; add it to this test's expected checks", job)
		}
	}
}
