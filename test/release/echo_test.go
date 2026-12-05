// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const echoWorkflowPath = "../../.github/workflows/echo-image.yml"

func loadEcho(t *testing.T) workflow {
	t.Helper()
	b, err := os.ReadFile(echoWorkflowPath)
	if err != nil {
		t.Fatalf("read the echo-image workflow: %v", err)
	}
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatalf("parse the echo-image workflow: %v", err)
	}
	if _, ok := w.Jobs["publish"]; !ok {
		t.Fatal("echo-image.yml has no `publish` job; these tests are written against it")
	}
	return w
}

// TestEchoImageRunScriptsCarryNoExpression: echo-image.yml inlines no `${{ }}`
// into any script at all. Every value reaches the shell through `env:`, so a
// dispatched ref or a step output is never parsed as shell source.
func TestEchoImageRunScriptsCarryNoExpression(t *testing.T) {
	w := loadEcho(t)
	scripts := 0
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if s.Run == "" {
				continue
			}
			scripts++
			exprs, err := expressions(s.Run)
			if err != nil {
				t.Errorf("%s/%s: %v", name, s.label(), err)
				continue
			}
			for _, e := range exprs {
				t.Errorf("%s/%s carries `${{ %s }}` in its script; pass it through `env:`", name, s.label(), e)
			}
		}
	}
	if scripts == 0 {
		t.Fatal("found no run: script in echo-image.yml; the parser or the file changed")
	}
}

// TestEchoImagePublishesOnlyFromMain: the first step of the publish job
// refuses any ref but refs/heads/main, before checkout or registry login, so a
// workflow_dispatch from another branch publishes and signs nothing. It is a
// shell comparison because Actions expression equality ignores case.
func TestEchoImagePublishesOnlyFromMain(t *testing.T) {
	steps := loadEcho(t).Jobs["publish"].Steps
	if len(steps) == 0 {
		t.Fatal("publish job has no steps")
	}
	first := steps[0]
	if first.Env["REF"] != "${{ github.ref }}" {
		t.Errorf("first step's env REF = %q; want ${{ github.ref }}", first.Env["REF"])
	}
	if !strings.Contains(first.Run, `[ "${REF}" != "refs/heads/main" ]`) || !strings.Contains(first.Run, "exit 1") {
		t.Errorf("first step does not refuse a ref other than refs/heads/main:\n%s", first.Run)
	}
	if first.If != "" || continues(first.ContinueOnError) {
		t.Errorf("the ref guard must not be conditional or continue on error (if=%q)", first.If)
	}
	if loadEcho(t).Jobs["publish"].If != "" || continues(loadEcho(t).Jobs["publish"].ContinueOnError) {
		t.Error("the publish job must not be conditional or continue on error")
	}
}

// TestEchoImagePushesNoMovingTag: examples pin the digest; a moving tag could
// be left on an older or unsigned build by overlapping runs.
func TestEchoImagePushesNoMovingTag(t *testing.T) {
	found := false
	for _, s := range loadEcho(t).Jobs["publish"].Steps {
		if !strings.HasPrefix(s.Uses, "docker/build-push-action@") {
			continue
		}
		found = true
		tags, _ := s.With["tags"].(string)
		n := 0
		for _, tag := range strings.Split(tags, "\n") {
			if tag = strings.TrimSpace(tag); tag == "" {
				continue
			}
			n++
			if !strings.HasSuffix(tag, ":sha-${{ github.sha }}") {
				t.Errorf("tag %q is not the immutable sha-<commit> tag", tag)
			}
		}
		if n == 0 {
			t.Error("build-push-action pushes no tag; the parser or the file changed")
		}
	}
	if !found {
		t.Fatal("no docker/build-push-action step found")
	}
}
