// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const repoMainURL = "https://github.com/Quinyte/assayd/blob/main/"

// Artifact Hub refuses to index a chart version whose annotations do not parse,
// and never indexes a published version again, so a mistake here is only seen
// after a release and only fixed by the next one.
func TestTheArtifactHubAnnotationsAreOnesItAccepts(t *testing.T) {
	raw, err := os.ReadFile(chartPath + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Annotations map[string]string `json:"annotations"`
	}
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		t.Fatal(err)
	}
	a := chart.Annotations

	// PackageCategoryFromName in artifacthub/hub refuses any other name.
	categories := []string{
		"ai-machine-learning", "database", "integration-delivery", "monitoring-logging",
		"networking", "security", "storage", "streaming-messaging", "skip-prediction",
	}
	if got := a["artifacthub.io/category"]; !slices.Contains(categories, got) {
		t.Errorf("artifacthub.io/category is %q; Artifact Hub accepts only %v", got, categories)
	}
	if got, err := strconv.ParseBool(a["artifacthub.io/operator"]); err != nil || !got {
		t.Errorf("artifacthub.io/operator is %q; want \"true\"", a["artifacthub.io/operator"])
	}

	// The CRDs it lists are exactly the ones the chart ships.
	var listed []map[string]string
	if err := yaml.Unmarshal([]byte(a["artifacthub.io/crds"]), &listed); err != nil {
		t.Fatalf("artifacthub.io/crds does not parse: %v", err)
	}
	var got, want []string
	for _, c := range listed {
		if c["displayName"] == "" || c["description"] == "" {
			t.Errorf("the artifacthub.io/crds entry for %s has no displayName or no description", c["name"])
		}
		got = append(got, c["name"]+" "+c["kind"]+" "+c["version"])
	}
	files, err := filepath.Glob(chartPath + "/crds/*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs under the chart: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var def struct {
			Metadata struct{ Name string }
			Spec     struct {
				Names    struct{ Kind string }
				Versions []struct{ Name string }
			}
		}
		if err := yaml.Unmarshal(b, &def); err != nil {
			t.Fatal(err)
		}
		for _, v := range def.Spec.Versions {
			want = append(want, def.Metadata.Name+" "+def.Spec.Names.Kind+" "+v.Name)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("artifacthub.io/crds lists %v; the chart ships %v", got, want)
	}

	var links []map[string]string
	if err := yaml.Unmarshal([]byte(a["artifacthub.io/links"]), &links); err != nil || len(links) == 0 {
		t.Fatalf("artifacthub.io/links is empty or does not parse: %v", err)
	}
	for _, l := range links {
		if l["name"] == "" || !strings.HasPrefix(l["url"], "https://") {
			t.Errorf("artifacthub.io/links entry %v needs a name and an https URL", l)
		}
		repoFileExists(t, l["url"])
	}
}

// Artifact Hub renders the chart's README away from the repository, so a
// relative link in it goes nowhere.
func TestTheChartReadmeLinksWorkOutsideTheRepository(t *testing.T) {
	readme, err := os.ReadFile(chartPath + "/README.md")
	if err != nil {
		t.Fatal(err)
	}
	links := regexp.MustCompile(`\]\(([^)]+)\)`).FindAllStringSubmatch(string(readme), -1)
	if len(links) == 0 {
		t.Fatal("found no links in the chart README; this test reads them")
	}
	for _, l := range links {
		if !strings.HasPrefix(l[1], "https://") {
			t.Errorf("the chart README links to %q; use the full https URL", l[1])
		}
		repoFileExists(t, l[1])
	}
}

// repoFileExists fails when url points into this repository's main branch at a
// file the checkout does not have.
func repoFileExists(t *testing.T, url string) {
	t.Helper()
	path, ok := strings.CutPrefix(url, repoMainURL)
	if !ok {
		return
	}
	path, _, _ = strings.Cut(path, "#")
	if _, err := os.Stat("../../" + path); err != nil {
		t.Errorf("%s is not in this repository: %v", url, err)
	}
}
