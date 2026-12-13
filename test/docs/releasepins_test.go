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

const (
	releaseNumber = `\d+\.\d+\.\d+`
	releaseSuffix = `(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?`
	versionArg    = `"` + releaseNumber + `[^"\n]*"|'` + releaseNumber + `[^'\n]*'|` + releaseNumber + `[^\s"'` + "`" + `]*`
	quotedArg     = `"(?:\\[^\n]|[^"\\\n])*"|'[^'\n]*'`
)

var (
	releasedHeading = regexp.MustCompile(`(?m)^## \[(` + releaseNumber + `)\]`)
	releasePin      = regexp.MustCompile(`--version(?:=|(?:[ \t]|\\\r?\n)+)(` + versionArg + `)|` +
		`\b(?:charts/assayd:|refs/tags/v|releases/tag/v)(` + releaseNumber + releaseSuffix + `)`)
	shellBoundary = regexp.MustCompile(quotedArg + `|\\\r?\n|&&|[;|\n]`)
	shellWord     = regexp.MustCompile(`(?:` + quotedArg + `|[^\s'"]+)+`)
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
			name:      "agentgateway exemption ends at the next invocation",
			changelog: changelog,
			install: "helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1 && \\\n" +
				"  helm install assayd oci://ghcr.io/quinyte/charts/assayd --version 0.6.0\n" +
				"helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1; helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.6.1\n" +
				"helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1 | helm template assayd oci://ghcr.io/quinyte/charts/assayd --version 0.6.2\n",
			want: []string{
				`docs/install.md:2: --version 0.6.0 pins 0.6.0, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:3: --version 0.6.1 pins 0.6.1, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: --version 0.6.2 pins 0.6.2, want 0.7.0 (first release in CHANGELOG.md)`,
			},
		},
		{
			name:      "equals and quoted flags are checked",
			changelog: changelog,
			install: `helm pull oci://ghcr.io/quinyte/charts/assayd --version=0.6.0
helm pull oci://ghcr.io/quinyte/charts/assayd --version "0.6.1"
helm pull oci://ghcr.io/quinyte/charts/assayd --version '0.6.2'
helm pull oci://ghcr.io/quinyte/charts/assayd --version="0.6.3"
helm pull oci://ghcr.io/quinyte/charts/assayd --version='0.7.0'
`,
			want: []string{
				`docs/install.md:1: --version=0.6.0 pins 0.6.0, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:2: --version "0.6.1" pins 0.6.1, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:3: --version '0.6.2' pins 0.6.2, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: --version="0.6.3" pins 0.6.3, want 0.7.0 (first release in CHANGELOG.md)`,
			},
		},
		{
			name:      "prerelease and build suffixes are part of the pin",
			changelog: changelog,
			install: `helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.7.0-rc.1
helm pull oci://ghcr.io/quinyte/charts/assayd --version='0.7.0+build.1'
oci://ghcr.io/quinyte/charts/assayd:0.7.0-rc.2+build.2
release.yml@refs/tags/v0.7.0-rc.3 https://github.com/Quinyte/assayd/releases/tag/v0.7.0+build.3
`,
			want: []string{
				`docs/install.md:1: --version 0.7.0-rc.1 pins 0.7.0-rc.1, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:2: --version='0.7.0+build.1' pins 0.7.0+build.1, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:3: charts/assayd:0.7.0-rc.2+build.2 pins 0.7.0-rc.2+build.2, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: refs/tags/v0.7.0-rc.3 pins 0.7.0-rc.3, want 0.7.0 (first release in CHANGELOG.md)`,
				`docs/install.md:4: releases/tag/v0.7.0+build.3 pins 0.7.0+build.3, want 0.7.0 (first release in CHANGELOG.md)`,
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
			install: "helm template agentgateway oci://ghcr.io/agentgateway/charts/agentgateway-crds \\\n" +
				`  --set 'example=a;b|c&&d' --set "example2=a;b|c&&d" --version="1.8.1"` + "\n",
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
	pins, start, line := 0, 0, 1
	// Split invocations without losing the physical line of a pin. Quoted
	// arguments and escaped newlines are not command separators.
	for _, boundary := range append(shellBoundary.FindAllStringIndex(install, -1), []int{len(install), len(install)}) {
		from, to := boundary[0], boundary[1]
		if from < to && strings.ContainsAny(install[from:from+1], `"'\`) {
			continue
		}
		command := install[start:from]
		dependency := isAgentgatewayHelm(command)
		for _, pin := range releasePin.FindAllStringSubmatchIndex(command, -1) {
			var version string
			if pin[2] >= 0 {
				if dependency {
					continue
				}
				version = strings.Trim(command[pin[2]:pin[3]], `"'`)
			} else {
				version = command[pin[4]:pin[5]]
			}
			pins++
			if version != latest {
				pinLine := line + strings.Count(command[:pin[0]], "\n")
				problems = append(problems, fmt.Sprintf("docs/install.md:%d: %s pins %s, want %s (first release in CHANGELOG.md)", pinLine, command[pin[0]:pin[1]], version, latest))
			}
		}
		line += strings.Count(install[start:to], "\n")
		start = to
	}
	if pins == 0 {
		return []string{"docs/install.md:1: no assayd release pins found"}
	}
	return problems
}

func isAgentgatewayHelm(command string) bool {
	const chartPrefix = "oci://ghcr.io/agentgateway/charts/"
	if !strings.Contains(command, chartPrefix) {
		return false
	}
	command = strings.NewReplacer("\\\r\n", "", "\\\n", "").Replace(command)
	words := shellWord.FindAllString(command, -1)
	if len(words) == 0 || words[0] != "helm" {
		return false
	}
	for _, word := range words[1:] {
		if strings.HasPrefix(strings.Trim(word, `"'`), chartPrefix) {
			return true
		}
	}
	return false
}
