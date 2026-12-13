// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	releasedHeading = regexp.MustCompile(`(?m)^## \[(\d+\.\d+\.\d+)\]`)
	releasePin      = regexp.MustCompile(`(?:--version[ \t]+|\bcharts/assayd:|\brefs/tags/v|\breleases/tag/v)(\d+\.\d+\.\d+)\b`)
)

func TestInstallReleasePins(t *testing.T) {
	changelog, err := os.ReadFile(filepath.Join(repoRoot, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	install, err := os.ReadFile(filepath.Join(repoRoot, "docs/install.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range checkReleasePins(string(changelog), string(install)) {
		t.Error(problem)
	}
}

func TestReleasePinFixtures(t *testing.T) {
	const changelog = "# Changelog\n\n## [Unreleased]\n\n## [0.7.0] - 2026-12-13\n\n## [0.6.0]\n"
	for _, tc := range []struct {
		name      string
		changelog string
		install   string
		want      []string
	}{
		{
			name:      "first released heading wins",
			changelog: changelog,
			install:   "helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.7.0\n",
		},
		{
			name:      "all pin forms are checked at their physical lines",
			changelog: changelog,
			install: "helm pull oci://ghcr.io/quinyte/charts/assayd \\\n" +
				"  --version 0.6.0\n" +
				"oci://ghcr.io/quinyte/charts/assayd:0.6.1\n" +
				"release.yml@refs/tags/v0.6.2 https://github.com/Quinyte/assayd/releases/tag/v0.6.3\n" +
				"helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1\n" +
				"Use `--version 0.6.4` to pin the chart.\n",
			want: []string{
				`docs/install.md:2: --version 0.6.0 pins 0.6.0, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:3: charts/assayd:0.6.1 pins 0.6.1, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: refs/tags/v0.6.2 pins 0.6.2, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: releases/tag/v0.6.3 pins 0.6.3, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:6: --version 0.6.4 pins 0.6.4, want 0.7.0 (first release in CHANGELOG.md)`,
			},
		},
		{
			name:      "no release heading",
			changelog: "## [Unreleased]\n\n### [0.7.0]\n\n[0.7.0]: https://example.com\n",
			install:   "oci://ghcr.io/quinyte/charts/assayd:0.7.0\n",
			want:      []string{"CHANGELOG.md:1: no released version heading (want ## [X.Y.Z])"},
		},
		{
			name:      "no assayd pins",
			changelog: changelog,
			install: "helm pull oci://ghcr.io/agentgateway/charts/agentgateway-crds \\\n" +
				"  --version 1.8.1\n",
			want: []string{"docs/install.md:1: no assayd release pins found"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkReleasePins(tc.changelog, tc.install); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func checkReleasePins(changelog, install string) []string {
	// The changelog is newest first. [Unreleased] does not match.
	heading := releasedHeading.FindStringSubmatch(changelog)
	if heading == nil {
		return []string{"CHANGELOG.md:1: no released version heading (want ## [X.Y.Z])"}
	}
	latest := heading[1]

	var problems []string
	pins := 0
	lines := strings.Split(install, "\n")
	start := 0
	for i, line := range lines {
		if strings.HasSuffix(line, "\\") {
			continue
		}
		// The agentgateway chart versions are dependency pins. Look at the
		// whole continued command, but report the pin's physical line.
		agentgatewayChart := strings.Contains(strings.Join(lines[start:i+1], "\n"), "oci://ghcr.io/agentgateway/charts/")
		for j := start; j <= i; j++ {
			for _, pin := range releasePin.FindAllStringSubmatch(lines[j], -1) {
				if strings.HasPrefix(pin[0], "--version") && agentgatewayChart {
					continue
				}
				pins++
				if pin[1] != latest {
					problems = append(problems, fmt.Sprintf("docs/install.md:%d: %s pins %s, want %s (first release in CHANGELOG.md)", j+1, pin[0], pin[1], latest))
				}
			}
		}
		start = i + 1
	}
	if pins == 0 {
		return []string{"docs/install.md:1: no assayd release pins found"}
	}
	return problems
}
