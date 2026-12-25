// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Artifact Hub reads the image list from an annotation holding YAML text, and
// the prerelease mark from one holding a boolean as text. The step's own
// script, after the pin step's, writes both into a copy of the real chart.
func TestTheChartIsDescribedForArtifactHub(t *testing.T) {
	if out, err := exec.Command("yq", "--version").CombinedOutput(); err != nil || !strings.Contains(string(out), "mikefarah") {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("the release uses the runner's mikefarah yq, and it is not here: %v\n%s", err, out)
		}
		t.Skip("mikefarah yq not on PATH; the release runner ships it")
	}
	chart := load(t).Jobs["chart"]
	pin, pinIndex := releaseStep(t, chart, "pin the chart to the published digest")
	describe, describeIndex := releaseStep(t, chart, "describe the release for Artifact Hub")
	_, pushIndex := releaseStep(t, chart, "package and push")
	if pinIndex >= describeIndex || describeIndex >= pushIndex || describe.If != "" ||
		!maps.Equal(describe.Env, map[string]string{"VERSION": "${{ needs.image.outputs.version }}"}) {
		t.Fatal("the chart must be described after its image is pinned and before it is packaged, on every release")
	}

	for _, tc := range []struct{ version, prerelease string }{
		{"0.9.0-rc.1", "true"},
		{"0.9.0", ""},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := releaseFixture(t)
			if err := os.MkdirAll(filepath.Join(dir, "charts/assayd"), 0o755); err != nil {
				t.Fatal(err)
			}
			annotations := func(data []byte) map[string]string {
				var c struct {
					Annotations map[string]string `yaml:"annotations"`
				}
				if err := yaml.Unmarshal(data, &c); err != nil {
					t.Fatal(err)
				}
				if c.Annotations == nil {
					return map[string]string{}
				}
				return c.Annotations
			}
			var want map[string]string
			for _, name := range []string{"Chart.yaml", "values.yaml"} {
				b, err := os.ReadFile("../../charts/assayd/" + name)
				if err != nil {
					t.Fatal(err)
				}
				writeReleaseFixture(t, dir, "charts/assayd/"+name, string(b))
				if name == "Chart.yaml" {
					want = annotations(b)
				}
			}
			for _, s := range []step{pin, describe} {
				if out, err := runRecordScript(t, dir, s.Run, "VERSION="+tc.version, "DIGEST="+imageDigest); err != nil {
					t.Fatalf("%s: %v\n%s", s.label(), err, out)
				}
			}
			got := annotations([]byte(readReleaseFixture(t, dir, "charts/assayd/Chart.yaml")))

			var images []map[string]string
			if err := yaml.Unmarshal([]byte(got["artifacthub.io/images"]), &images); err != nil {
				t.Fatalf("the image list is not a YAML list: %v\n%s", err, got["artifacthub.io/images"])
			}
			if len(images) != 1 || !maps.Equal(images[0], map[string]string{
				"name": "operator", "image": "ghcr.io/quinyte/assayd-operator@" + imageDigest,
			}) {
				t.Errorf("the chart must name exactly the operator image it pins; got %v", images)
			}
			// Everything the chart already said stays as it was.
			want["artifacthub.io/images"] = got["artifacthub.io/images"]
			if tc.prerelease != "" {
				want["artifacthub.io/prerelease"] = tc.prerelease
			}
			if !maps.Equal(got, want) {
				t.Errorf("annotations are %v, want %v", got, want)
			}
		})
	}
}

// The ownership file goes to the one tag Artifact Hub reads, with the layer
// type it looks for, and carries the repository ID and nothing else: an
// `owners` entry would publish an email address. The listing job's place after
// finalize, and its permissions, are pinned by TestPublishedReleaseGraph.
func TestTheOwnershipFileGoesWhereArtifactHubLooks(t *testing.T) {
	file, err := os.ReadFile("../../charts/artifacthub-repo.yml")
	if err != nil {
		t.Fatal(err)
	}
	var owner map[string]any
	if err := yaml.Unmarshal(file, &owner); err != nil {
		t.Fatal(err)
	}
	id, _ := owner["repositoryID"].(string)
	if len(owner) != 1 || !regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Errorf("the ownership file must hold a repository ID and nothing else; got %v", owner)
	}

	listing := load(t).Jobs["listing"]
	checkout, _ := releaseStep(t, listing, "actions/checkout")
	if checkout.With["persist-credentials"] != false {
		t.Error("the listing job needs no Git credentials")
	}
	push, pushIndex := releaseStep(t, listing, "push the ownership file")
	for _, label := range []string{"actions/checkout", "oras-project/setup-oras", "docker/login-action"} {
		if s, i := releaseStep(t, listing, label); s.If != "" || i >= pushIndex {
			t.Errorf("%s must run before the push: if=%q", label, s.If)
		}
	}
	if push.If != "" {
		t.Errorf("the push must run on every release: if=%q", push.If)
	}

	dir := releaseFixture(t)
	if err := os.Mkdir(filepath.Join(dir, "charts"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "charts/artifacthub-repo.yml", string(file))
	writeReleaseFixture(t, dir, "oras", `#!/bin/sh
test -f artifacthub-repo.yml || exit 6
printf '%s\n' "$@" > "$STUB_DIR/oras.args"
exit "$ORAS_STATUS"
`)
	env := []string{"REGISTRY=ghcr.io", "CHART_NAME=quinyte/charts/assayd"}
	if out, err := runRecordScript(t, dir, push.Run, append(env, "ORAS_STATUS=0")...); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	want := strings.Join([]string{
		"push", "ghcr.io/quinyte/charts/assayd:artifacthub.io",
		"--config", "/dev/null:application/vnd.cncf.artifacthub.config.v1+yaml",
		"artifacthub-repo.yml:application/vnd.cncf.artifacthub.repository-metadata.layer.v1.yaml",
	}, "\n") + "\n"
	if got := readReleaseFixture(t, dir, "oras.args"); got != want {
		t.Errorf("oras was called with:\n%s\nwant:\n%s", got, want)
	}
	if _, err := runRecordScript(t, dir, push.Run, append(env, "ORAS_STATUS=1")...); err == nil {
		t.Error("a failed push must fail the job")
	}
}
